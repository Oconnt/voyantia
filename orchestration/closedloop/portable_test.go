package closedloop

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voyantia/skills"
	"voyantia/state"
)

// This Engine fixture implements the subset of Engine HTTP used by the executor and
// starts the production portable worker against a TLS controller and a durable directory.
type engineFixture struct {
	t *testing.T
	sync.Mutex
	volume           object
	container        dockerContainer
	env              map[string]string
	workspace        string
	cancel           context.CancelFunc
	done             chan struct{}
	created, removed int
}

func (e *engineFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.Lock()
	defer e.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1.46")
	switch {
	case path == "/version":
		send(w, 200, object{"ApiVersion": "1.46"})
	case strings.HasPrefix(path, "/networks/"):
		send(w, 200, object{"Id": "net-id", "Internal": true, "Driver": "bridge"})
	case path == "/volumes/create":
		var v object
		_ = json.NewDecoder(r.Body).Decode(&v)
		e.volume = v
		send(w, 201, v)
	case strings.HasPrefix(path, "/volumes/"):
		if e.volume == nil {
			http.NotFound(w, r)
			return
		}
		if r.Method == "DELETE" {
			e.volume = nil
			w.WriteHeader(204)
			return
		}
		send(w, 200, e.volume)
	case path == "/containers/create":
		var body struct {
			Image, User string
			Env, Cmd    []string
			Labels      map[string]string
			HostConfig  struct {
				NetworkMode    string
				ReadonlyRootfs bool
				Mounts         []struct{ Type, Source, Target string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			e.t.Error(err)
		}
		h := body.HostConfig
		if h.NetworkMode != "net-id" || !h.ReadonlyRootfs || len(h.Mounts) != 1 || h.Mounts[0].Type != "volume" || h.Mounts[0].Target != "/workspace" || body.User != "65532:65532" || len(body.Cmd) != 1 || body.Cmd[0] != "-ax-worker" {
			e.t.Error("unexpected Docker isolation or entry point")
		}
		if e.container.ID != "" {
			http.Error(w, "duplicate", 409)
			return
		}
		e.created++
		e.env = map[string]string{}
		for _, entry := range body.Env {
			k, v, _ := strings.Cut(entry, "=")
			e.env[k] = v
		}
		e.container.ID = Digest([]byte(fmt.Sprint(e.created)))
		e.container.Config.Labels = body.Labels
		e.container.Config.Image = body.Image
		e.container.State.Status = "created"
		send(w, 201, object{"Id": e.container.ID})
	case strings.HasSuffix(path, "/json"):
		if e.container.ID == "" {
			http.NotFound(w, r)
			return
		}
		send(w, 200, e.container)
	case strings.HasSuffix(path, "/start"):
		e.container.State.Running = true
		e.container.State.Status = "running"
		ctx, cancel := context.WithCancel(e.t.Context())
		e.cancel = cancel
		e.done = make(chan struct{})
		id := e.container.ID
		env, done := e.env, e.done
		go func() {
			defer close(done)
			_ = runDockerWorkload(ctx, env["AX_CONTROL_URL"], env["AX_TASK_ID"], env["AX_GENERATION"], env["AX_WORKLOAD_TOKEN"], env["AX_CONTROL_CA"], e.workspace)
			e.Lock()
			if e.container.ID == id {
				e.container.State.Running = false
				e.container.State.Status = "exited"
			}
			e.Unlock()
		}()
		w.WriteHeader(204)
	case r.Method == "DELETE" && strings.HasPrefix(path, "/containers/"):
		if strings.TrimPrefix(path, "/containers/") != e.container.ID {
			e.t.Error("deletion did not use observed identity")
		}
		if e.cancel != nil {
			e.cancel()
		}
		e.removed++
		e.container = dockerContainer{}
		w.WriteHeader(204)
	default:
		e.t.Errorf("unexpected Engine request %s %s", r.Method, path)
		http.NotFound(w, r)
	}
}
func (e *engineFixture) listen(t *testing.T) string {
	dir, err := os.MkdirTemp("", "axsock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := http.Server{Handler: e}
	go server.Serve(ln)
	t.Cleanup(func() {
		server.Close()
		e.Lock()
		if e.cancel != nil {
			e.cancel()
		}
		done := e.done
		e.Unlock()
		if done != nil {
			<-done
		}
	})
	return path
}
func TestPortableWorkflow(t *testing.T) {
	for _, backend := range []string{"local", "docker"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			store, err := state.OpenStore(ctx, filepath.Join(dir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			var writes atomic.Int32
			var targetMu sync.Mutex
			image, action, tag := "old:v2", "", "\"v1\""
			t.Setenv("TEST_RELEASE_CREDENTIAL", "release-token")
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetMu.Lock()
				defer targetMu.Unlock()
				if r.Header.Get("Authorization") != "Bearer release-token" {
					t.Error("missing target credential")
					http.Error(w, "auth", 401)
					return
				}
				if r.Method == "PUT" {
					var cmd struct {
						UID, Image string
						Expected   string `json:"expected_image"`
						Action     string `json:"action_id"`
					}
					_ = json.NewDecoder(r.Body).Decode(&cmd)
					if cmd.UID != "svc1" || cmd.Expected != image || r.Header.Get("If-Match") != tag || r.Header.Get("Idempotency-Key") != cmd.Action || cmd.Action == "" {
						t.Error("missing action fence")
						http.Error(w, "changed", 412)
						return
					}
					writes.Add(1)
					image, action, tag = cmd.Image, cmd.Action, "\"v2\""
					http.Error(w, "lost receipt", 502)
					return
				}
				w.Header().Set("ETag", tag)
				send(w, 200, Deployment{UID: "svc1", Image: image, ActionID: action, Ready: true})
			}))
			defer target.Close()
			prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				v := "20"
				if strings.Contains(r.URL.Query().Get("query"), "status=") {
					v = "0.1"
					if writes.Load() > 0 {
						v = "0.001"
					}
				}
				send(w, 200, object{"status": "success", "data": object{"resultType": "vector", "result": []object{{"value": []any{time.Now().Unix(), v}}}}})
			}))
			defer prom.Close()
			rule := Rule{TargetDriver: "http", TargetURL: target.URL, TargetTokenEnv: "TEST_RELEASE_CREDENTIAL", Deployment: "checkout", RestoreImage: "good@sha256:" + strings.Repeat("a", 64), MinRate: 1, MaxError: .01, Windows: 2, MaxRounds: 3, IntervalSeconds: 1, ApprovalMinutes: 10}
			cfg := Config{Backend: backend, Tenant: "ops", WorkspaceDir: filepath.Join(dir, "work"), MaxConcurrent: 1, Approvers: []string{"sre"}, Rules: map[string]Rule{"checkout": rule}}
			c := &Control{Config: cfg, Store: store, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Running: func(string) bool { return true }, Generate: func(context.Context, Snapshot, string) (string, error) {
				return `{"summary":"错误率升高","impact":"checkout","facts":[{"text":"版本与异常指标","evidence_ids":["metrics.current","deployment"]}],"hypotheses":[],"actions":["复检"],"gaps":[],"request_restore":true}`, nil
			}}
			c.Metrics, err = skills.NewPrometheus(prom.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /v1/ax/runtime/{id}/{operation}", c.RuntimeHTTP)
			controlAPI := httptest.NewTLSServer(mux)
			defer controlAPI.Close()
			engine := &engineFixture{t: t, workspace: t.TempDir()}
			if backend == "docker" {
				c.Config.DockerSocket = engine.listen(t)
				c.Config.DockerNetwork = "closed"
				c.Config.API = controlAPI.URL
				c.Config.Image = "sha256:" + strings.Repeat("1", 64)
				ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: controlAPI.Certificate().Raw})
				c.Config.RuntimeCA = filepath.Join(dir, "ca.pem")
				if err = os.WriteFile(c.Config.RuntimeCA, ca, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err = c.OpenBackend(ctx); err != nil {
				t.Fatal(err)
			}
			defer func() { c.Executor.Close() }()
			now := time.Now().UTC()
			id := Digest([]byte(t.Name()))
			snap := Snapshot{Backend: backend, BackendLocation: c.Config.Location(), Service: "checkout", Rule: rule, Image: c.Config.Image, Revision: 1}
			b, _ := json.Marshal(snap)
			err = store.EnqueueTasks(ctx, []state.Event{{ID: id, AgentID: "sre", Service: "checkout", StartedAt: now, Tenant: "ops", EventType: "alert", Status: "firing"}}, []state.TaskSeed{{Tenant: "ops", Deadline: now.Add(time.Hour), Snapshot: b}}, now, 4)
			if err != nil {
				t.Fatal(err)
			}
			get := func() state.Task {
				t.Helper()
				v, err := store.Task(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			tick := func() {
				t.Helper()
				if err := c.reconcile(ctx, get(), time.Now().UTC()); err != nil && !errors.Is(err, state.ErrLeaseLost) {
					t.Fatal(err)
				}
			}
			until := func(test func(state.Task) bool, drive bool) {
				t.Helper()
				end := time.Now().Add(18 * time.Second)
				for time.Now().Before(end) {
					if test(get()) {
						return
					}
					if drive {
						tick()
					}
					time.Sleep(20 * time.Millisecond)
				}
				v := get()
				t.Fatalf("timeout: %s %s %s", v.Phase, v.Sandbox, v.Outcome)
			}
			tick()
			tick()
			until(func(t state.Task) bool { return t.Phase == "waiting_approval" }, false)
			pending := get()
			if pending.Approval == nil || writes.Load() != 0 {
				t.Fatal("approval boundary")
			}
			if err = store.CheckExecutionBackend(ctx, "wrong", "wrong"); err == nil {
				t.Fatal("unsafe backend change allowed")
			}
			until(func(t state.Task) bool { return t.Sandbox == "suspended" }, true)
			// Approval can arrive after a controller restart while no worker exists.
			c.Executor.Close()
			if err = c.OpenBackend(ctx); err != nil {
				t.Fatal(err)
			}
			a := pending.Approval
			for range 2 {
				if err = c.Decide(ctx, id, a.ID, a.Digest, "sre", "approved", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			tick()
			tick()
			until(func(t state.Task) bool { return t.Phase == "verifying" && len(t.Verification) == 1 }, false)
			interrupted := get()
			if c.Executor.Authenticate(ctx, interrupted, "wrong-token") {
				t.Fatal("invalid workload token accepted")
			}
			// Lose the verifier between two windows. The platform must resume at the
			// second window in a new generation without calling Restore again.
			if _, err := c.Executor.Stop(ctx, interrupted); err != nil {
				t.Fatal(err)
			}
			until(func(t state.Task) bool { return t.Phase == "closed" }, true)
			final := get()
			if final.Outcome != "已验证恢复" || final.Generation != 3 || final.RuntimeRestarts != 1 || final.Action != "confirmed" || writes.Load() != 1 || len(final.Verification) != 2 {
				t.Fatalf("%s %s %d", final.Outcome, final.Action, writes.Load())
			}
			until(func(t state.Task) bool { return t.Sandbox == "terminated" }, true)
			if backend == "docker" {
				engine.Lock()
				defer engine.Unlock()
				if engine.volume != nil || engine.created != 3 || engine.removed != 3 {
					t.Fatal("Docker lifecycle incomplete")
				}
			} else if _, err = os.Stat(filepath.Join(c.Config.WorkspaceDir, "ops", id)); !os.IsNotExist(err) {
				t.Fatal("local workspace still present", err)
			}
		})
	}
}

func TestExecutorConfiguration(t *testing.T) {
	for kind, name := range map[string]string{"local": "local.example.json", "docker": "docker.example.json", "k8s": "ax.example.json"} {
		cfg, err := LoadConfig(filepath.Join("..", "..", "deploy", "ax", name))
		if err != nil || cfg.Backend != kind || cfg.MaxConcurrent != 4 {
			t.Fatalf("%s config: %v", kind, err)
		}
		if kind == "local" && !filepath.IsAbs(cfg.WorkspaceDir) {
			t.Fatal("workspace must resolve relative to the config")
		}
	}
	dir := t.TempDir()
	load := func(c Config) (*Config, error) {
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "ax.json")
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(path)
	}
	old, err := LoadConfig(filepath.Join("..", "..", "deploy", "ax", "ax.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	old.Backend = ""
	cfg, err := load(*old)
	if err != nil || cfg.Backend != "k8s" {
		t.Fatal("legacy Kubernetes config", err)
	}
	var oldTask state.Task
	if err := json.Unmarshal([]byte(`{"pod_uid":"pod-1","generation":2}`), &oldTask); err != nil || oldTask.InstanceID != "pod-1" || oldTask.Generation != 2 {
		t.Fatal("legacy workload identity", err)
	}
	portable := Config{Backend: "local", Tenant: "ops", WorkspaceDir: "work", MaxConcurrent: 1, TimeoutMinutes: 1, ModelHosts: []string{"example.test"}}
	if _, err := load(portable); err != nil {
		t.Fatal(err)
	}
	portable.Backend = "docker"
	if _, err := load(portable); err == nil {
		t.Fatal("incomplete Docker config accepted")
	}
	portable.Backend = "unknown"
	if _, err := load(portable); err == nil {
		t.Fatal("unknown backend accepted")
	}
}

func TestLocalWorkspaceOwnership(t *testing.T) {
	c := &Control{Config: Config{Backend: "local", Tenant: "ops", WorkspaceDir: t.TempDir()}}
	executor, err := newLocalExecutor(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer executor.Close()
	other, err := newLocalExecutor(t.Context(), c)
	if err == nil {
		other.Close()
		t.Fatal("two executors opened the same workspace")
	}
	task := state.Task{ID: Digest([]byte(t.Name())), Tenant: "ops"}
	workspace, err := executor.workspace(task, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = putFile(filepath.Join(workspace, "owner"), []byte("foreign")); err != nil {
		t.Fatal(err)
	}
	if removed, err := executor.Release(t.Context(), task); err == nil || removed {
		t.Fatal("removed foreign workspace")
	}
}
