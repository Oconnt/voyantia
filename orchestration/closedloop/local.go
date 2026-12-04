package closedloop

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"voyantia/state"
)

type localInstance struct {
	id, token  string
	generation int
	cancel     context.CancelFunc
	done       chan struct{}
}
type localExecutor struct {
	log        *slog.Logger
	root, path string
	ctx        context.Context
	server     *http.Server
	lock       *sql.DB
	tx         *sql.Tx
	mu         sync.Mutex
	workers    map[string]*localInstance
	run        func(context.Context, *workload, string, bool) error
}

func newLocalExecutor(ctx context.Context, c *Control) (*localExecutor, error) {
	root := filepath.Join(c.Config.WorkspaceDir, c.Config.Tenant)
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	// Holding a SQLite write transaction makes ownership exclusive across processes.
	// The OS releases the lock on process death, including on Windows.
	db, err := sql.Open("sqlite", filepath.Join(root, "executor.lock.db"))
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err == nil {
		_, err = tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS owner(id INTEGER PRIMARY KEY)")
		if err == nil {
			_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO owner VALUES(1)")
		}
	}
	if err != nil {
		if tx != nil {
			_ = tx.Rollback()
		}
		_ = db.Close()
		return nil, fmt.Errorf("local workspace unavailable or already in use: %w", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tx.Rollback()
		db.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/ax/runtime/{id}/{operation}", c.RuntimeHTTP)
	l := &localExecutor{
		root: root, path: "http://" + ln.Addr().String() + "/v1/ax/runtime/",
		log: c.Log, ctx: ctx, lock: db, tx: tx,
		workers: make(map[string]*localInstance), run: runRuntime,
		server: &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second},
	}
	go func() { _ = l.server.Serve(ln) }()
	return l, nil
}
func (l *localExecutor) workspace(t state.Task, create bool) (string, error) {
	if !taskIDPattern.MatchString(t.ID) {
		return "", errors.New("invalid task ID")
	}
	dir := filepath.Join(l.root, t.ID)
	marker := filepath.Join(dir, "owner")
	if create {
		if err := os.Mkdir(dir, 0700); err == nil {
			if err = putFile(marker, []byte(t.Tenant+"/"+t.ID)); err != nil {
				return "", err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("invalid workspace directory")
	}
	b, err := os.ReadFile(marker)
	if err != nil || string(b) != t.Tenant+"/"+t.ID {
		return "", errors.New("workspace ownership mismatch")
	}
	return dir, nil
}
func localStatus(w *localInstance) Instance {
	if w == nil {
		return Instance{}
	}
	select {
	case <-w.done:
		return Instance{ID: w.id, Exited: true}
	default:
		return Instance{ID: w.id, Ready: true}
	}
}
func (l *localExecutor) Ensure(_ context.Context, t state.Task, _ Snapshot) (Instance, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := l.workers[t.ID]; w != nil {
		if w.generation != t.Generation {
			return Instance{}, ErrConflict
		}
		return localStatus(w), nil
	}
	dir, err := l.workspace(t, t.Digest == "")
	if err != nil {
		return Instance{}, err
	}
	ctx, cancel := context.WithDeadline(l.ctx, t.Deadline)
	w := &localInstance{rand.Text(), rand.Text(), t.Generation, cancel, make(chan struct{})}
	l.workers[t.ID] = w
	api := &workload{
		endpoint: l.path + t.ID + "/", generation: strconv.Itoa(t.Generation), token: w.token,
		client: &http.Client{
			Transport:     &http.Transport{Proxy: nil},
			Timeout:       85 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	go func() {
		defer close(w.done)
		defer cancel()
		defer api.client.CloseIdleConnections()
		if err := l.run(ctx, api, dir, true); err != nil && ctx.Err() == nil && l.log != nil {
			l.log.Warn("local task runtime exited", "task", t.ID, "generation", t.Generation, "error", err)
		}
	}()
	return localStatus(w), nil
}
func (l *localExecutor) Inspect(_ context.Context, t state.Task) (Instance, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.workers[t.ID]
	if w != nil && w.generation != t.Generation {
		return Instance{}, ErrConflict
	}
	return localStatus(w), nil
}
func (l *localExecutor) Stop(_ context.Context, t state.Task) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.workers[t.ID]
	if w == nil {
		return true, nil
	}
	if w.generation != t.Generation || (t.InstanceID != "" && t.InstanceID != w.id) {
		return false, ErrConflict
	}
	w.cancel()
	select {
	case <-w.done:
		delete(l.workers, t.ID)
		return true, nil
	default:
		return false, nil
	}
}
func (l *localExecutor) Release(_ context.Context, t state.Task) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.workers[t.ID] != nil {
		return false, ErrConflict
	}
	dir, err := l.workspace(t, false)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	err = os.RemoveAll(dir)
	return err == nil, err
}
func (l *localExecutor) Authenticate(_ context.Context, t state.Task, token string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.workers[t.ID]
	return w != nil && w.generation == t.Generation && t.InstanceID == w.id && hmac.Equal([]byte(w.token), []byte(token)) && localStatus(w).Ready
}
func (l *localExecutor) Close() error {
	l.mu.Lock()
	var pending []chan struct{}
	for _, w := range l.workers {
		w.cancel()
		pending = append(pending, w.done)
	}
	l.mu.Unlock()
	_ = l.server.Close()
	for _, done := range pending {
		<-done
	}
	_ = l.tx.Rollback()
	return l.lock.Close()
}
