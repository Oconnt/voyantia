package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const maxAttempts = 3

var (
	ErrQueueFull    = errors.New("incident capacity reached")
	ErrLeaseLost    = errors.New("incident lease lost")
	ErrNotRetryable = errors.New("incident is not failed")
)

// Event is the durable input to an agent. An empty type denotes a legacy alert.
type Event struct {
	Tenant    string          `json:"tenant,omitempty"`
	EventType string          `json:"type,omitempty"`
	EventID   string          `json:"event_id,omitempty"`
	Source    string          `json:"source,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`

	AgentID       string    `json:"agent_id,omitempty"`
	Message       string    `json:"message,omitempty"`
	CorrelationID string    `json:"correlation_id"`
	ID            string    `json:"id"`
	Service       string    `json:"service"`
	Name          string    `json:"name"`
	Status        string    `json:"status"`
	Severity      string    `json:"severity,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	EndedAt       time.Time `json:"ended_at,omitempty"`
}

// Alert is retained for existing storage backends and incident investigators.
type Alert = Event

func (a Event) PromptText() string {
	if len(a.Payload) == 0 {
		return a.Message
	}
	return a.Message + "\n事件数据（JSON）：\n" + string(a.Payload)
}

type Incident struct {
	Alert
	State        string          `json:"state"`
	Attempts     int             `json:"attempts"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	Evidence     json.RawMessage `json:"evidence,omitempty"`
	Report       json.RawMessage `json:"report,omitempty"`
	Failure      string          `json:"failure,omitempty"`
	AttemptLimit int             `json:"-"`
}

type Change struct {
	ID      string    `json:"id"`
	Service string    `json:"service"`
	At      time.Time `json:"at"`
	Summary string    `json:"summary"`
}

type Store struct {
	db *sql.DB
}

func OpenStore(ctx context.Context, path string) (*Store, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(absolute, os.O_CREATE|os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: absolute, RawQuery: "_pragma=busy_timeout%285000%29&_pragma=journal_mode%28WAL%29&_pragma=synchronous%28FULL%29&_pragma=foreign_keys%281%29"}).String()
	return openSQLite(ctx, dsn)
}

func openSQLite(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize incident store: %w", err)
	}
	return &Store{db: db}, nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		_, err = tx.ExecContext(ctx, `
CREATE TABLE incidents (
 id TEXT PRIMARY KEY,
 alert TEXT NOT NULL,
 service TEXT NOT NULL,
 state TEXT NOT NULL CHECK (state IN ('queued','running','completed','failed')),
 attempts INTEGER NOT NULL DEFAULT 0,
 attempt_limit INTEGER NOT NULL,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 available_at INTEGER NOT NULL,
 lease_until INTEGER NOT NULL DEFAULT 0,
 evidence TEXT NOT NULL DEFAULT '',
 report TEXT NOT NULL DEFAULT '',
 failure TEXT NOT NULL DEFAULT ''
);
CREATE INDEX incidents_queue ON incidents(state, available_at, lease_until);
CREATE INDEX incidents_timeline ON incidents(created_at DESC, id DESC);
CREATE INDEX incidents_service_timeline ON incidents(service, created_at DESC, id DESC);
CREATE TABLE changes (
 service TEXT NOT NULL,
 id TEXT NOT NULL,
 occurred_at INTEGER NOT NULL,
 summary TEXT NOT NULL,
 PRIMARY KEY(service, id)
);
CREATE INDEX changes_timeline ON changes(service, occurred_at DESC);
PRAGMA user_version=1;`)
		if err != nil {
			return err
		}
		fallthrough
	case 1:
		if _, err = tx.ExecContext(ctx, `ALTER TABLE incidents ADD COLUMN agent_id TEXT NOT NULL DEFAULT '';
CREATE INDEX incidents_agent_queue ON incidents(agent_id,state,available_at);
PRAGMA user_version=2;`); err != nil {
			return err
		}
		fallthrough
	case 2:
		if _, err = tx.ExecContext(ctx, taskSchema); err != nil {
			return err
		}
		fallthrough
	case 3:
		if _, err = tx.ExecContext(ctx, taskHistorySchema); err != nil {
			return err
		}
		fallthrough
	case 4:
		if _, err = tx.ExecContext(ctx, workflowTaskSchema); err != nil {
			return err
		}
	case 5:
	default:
		return fmt.Errorf("unsupported schema version %d", version)
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Enqueue(ctx context.Context, alerts []Alert, now time.Time, capacity int) error {
	return s.enqueue(ctx, alerts, nil, now, capacity)
}

func (s *Store) enqueue(ctx context.Context, alerts []Alert, seeds []TaskSeed, now time.Time, capacity int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM incidents WHERE state IN ('queued','running')").Scan(&count); err != nil {
		return err
	}
	for i, alert := range alerts {
		body, err := json.Marshal(alert)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO incidents(id, alert, service, agent_id, state, attempt_limit, created_at, updated_at, available_at)
VALUES (?, ?, ?, ?, 'queued', ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
			alert.ID, string(body), alert.Service, alert.AgentID, maxAttempts, now.UnixMilli(), now.UnixMilli(), now.UnixMilli())
		if err != nil {
			return err
		}
		added, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if added == 1 && seeds != nil {
			if err := insertTask(ctx, tx, alert, seeds[i], now); err != nil {
				return err
			}
		}
		count += int(added)
		if count > capacity {
			return ErrQueueFull
		}
	}
	return tx.Commit()
}

const incidentColumns = "alert, state, attempts, created_at, updated_at, evidence, report, failure, attempt_limit"

type scanner interface{ Scan(...any) error }

func scanIncident(row scanner) (Incident, error) {
	var i Incident
	var alert, evidence, report string
	var created, updated int64
	if err := row.Scan(&alert, &i.State, &i.Attempts, &created, &updated, &evidence, &report, &i.Failure, &i.AttemptLimit); err != nil {
		return Incident{}, err
	}
	if err := json.Unmarshal([]byte(alert), &i.Alert); err != nil {
		return Incident{}, err
	}
	if evidence != "" {
		i.Evidence = json.RawMessage(evidence)
	}
	if report != "" {
		i.Report = json.RawMessage(report)
	}
	i.CreatedAt, i.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
	return i, nil
}

func (s *Store) Get(ctx context.Context, id string) (Incident, error) {
	return scanIncident(s.db.QueryRowContext(ctx, "SELECT "+incidentColumns+" FROM incidents WHERE id=?", id))
}

func (s *Store) List(ctx context.Context, service string, after int64, afterID string, limit int) ([]Incident, error) {
	query := `SELECT alert, state, attempts, created_at, updated_at, '', '', failure, attempt_limit
FROM incidents WHERE `
	args := make([]any, 0, 4)
	if service != "" {
		query += "service=? AND "
		args = append(args, service)
	}
	query += "(created_at, id) < (?, ?) ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, after, afterID, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]Incident, 0, limit)
	for rows.Next() {
		item, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) Claim(ctx context.Context, now time.Time, lease time.Duration) (Incident, error) {
	return s.ClaimFor(ctx, "", now, lease)
}

func (s *Store) AgentBusy(ctx context.Context, id string) (bool, error) {
	var busy bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM incidents WHERE agent_id=? AND state IN ('queued','running'))", id).Scan(&busy)
	return busy, err
}

func (s *Store) ClaimFor(ctx context.Context, agentID string, now time.Time, lease time.Duration) (Incident, error) {
	current := now.UnixMilli()
	_, err := s.db.ExecContext(ctx, `UPDATE incidents SET state='failed', updated_at=?, lease_until=0, failure='worker lease expired at retry limit'
WHERE state='running' AND lease_until<=? AND attempts>=attempt_limit AND NOT EXISTS(SELECT 1 FROM ax_tasks WHERE ax_tasks.id=incidents.id)`, current, current)
	if err != nil {
		return Incident{}, err
	}
	return scanIncident(s.db.QueryRowContext(ctx, `UPDATE incidents
SET state='running', attempts=attempts+1, lease_until=?, updated_at=?, failure=''
WHERE id=(SELECT id FROM incidents WHERE agent_id IN ('', ?) AND attempts<attempt_limit AND NOT EXISTS(SELECT 1 FROM ax_tasks WHERE ax_tasks.id=incidents.id) AND
 ((state='queued' AND available_at<=?) OR (state='running' AND lease_until<=?))
 ORDER BY available_at, created_at, id LIMIT 1)
RETURNING `+incidentColumns, now.Add(lease).UnixMilli(), current, agentID, current, current))
}

func (s *Store) Finish(ctx context.Context, job Incident, now time.Time, evidence json.RawMessage, report, failure string) error {
	state, available := "completed", now
	if failure != "" {
		state = "failed"
		if job.Attempts < job.AttemptLimit {
			state = "queued"
			available = now.Add(time.Duration(job.Attempts-job.AttemptLimit+maxAttempts) * 30 * time.Second)
		}
	}
	res, err := s.db.ExecContext(ctx, `UPDATE incidents SET state=?, updated_at=?, available_at=?, lease_until=0,
 evidence=?, report=?, failure=? WHERE id=? AND state='running' AND attempts=? AND lease_until>?`,
		state, now.UnixMilli(), available.UnixMilli(), string(evidence), report, failure, job.ID, job.Attempts, now.UnixMilli())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrLeaseLost
	}
	return err
}

func (s *Store) RecordChange(ctx context.Context, c Change) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO changes (service,id,occurred_at,summary)
VALUES (?, ?, ?, ?) ON CONFLICT(service,id) DO UPDATE SET summary=excluded.summary
WHERE changes.occurred_at=excluded.occurred_at AND changes.summary=excluded.summary`,
		c.Service, c.ID, c.At.UnixMilli(), c.Summary)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) RecentChanges(ctx context.Context, service string, from, to time.Time) ([]Change, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, occurred_at, summary FROM changes
WHERE service=? AND occurred_at BETWEEN ? AND ? ORDER BY occurred_at DESC,id LIMIT 20`,
		service, from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Change, 0)
	for rows.Next() {
		item := Change{Service: service}
		var at int64
		if err := rows.Scan(&item.ID, &at, &item.Summary); err != nil {
			return nil, err
		}
		item.At = time.UnixMilli(at).UTC()
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) Counts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT state, count(*) FROM incidents GROUP BY state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{"queued": 0, "running": 0, "completed": 0, "failed": 0}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		counts[state] = n
	}
	return counts, rows.Err()
}

func (s *Store) Prune(ctx context.Context, cutoff time.Time) error {
	if err := s.ExpireWorkflowTasks(ctx, time.Now()); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM workflow_tasks WHERE finished_at>0 AND finished_at<?", cutoff.UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM incidents WHERE state IN ('completed','failed') AND updated_at<? AND NOT EXISTS(SELECT 1 FROM ax_tasks WHERE ax_tasks.id=incidents.id AND (due>=0 OR json_extract(document,'$.sandbox')='retained')) AND NOT EXISTS(SELECT 1 FROM ax_deliveries WHERE task_id=incidents.id AND state!='delivered')`, cutoff.UnixMilli()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM changes WHERE occurred_at<?", cutoff.UnixMilli())
	return err
}

func (s *Store) Release(ctx context.Context, job Incident, now time.Time) error {
	// Preserve the claim number as a fence while restoring the attempt budget.
	_, err := s.db.ExecContext(ctx, `UPDATE incidents SET state='queued', attempt_limit=attempt_limit+1,
available_at=?, updated_at=?, lease_until=0, failure='worker shut down during investigation'
WHERE id=? AND state='running' AND attempts=? AND lease_until>?`,
		now.UnixMilli(), now.UnixMilli(), job.ID, job.Attempts, now.UnixMilli())
	return err
}

func (s *Store) Retry(ctx context.Context, id string, now time.Time, capacity int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	if err := tx.QueryRowContext(ctx, "SELECT state FROM incidents WHERE id=?", id).Scan(&state); err != nil {
		return err
	}
	if state != "failed" {
		return ErrNotRetryable
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM incidents WHERE state IN ('queued','running')").Scan(&count); err != nil {
		return err
	}
	if count >= capacity {
		return ErrQueueFull
	}
	_, err = tx.ExecContext(ctx, `UPDATE incidents SET state='queued', attempt_limit=attempts+?, failure='',
available_at=?, updated_at=?, lease_until=0 WHERE id=? AND state='failed'`, maxAttempts, now.UnixMilli(), now.UnixMilli(), id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Ready(ctx context.Context) error {
	var n int
	return s.db.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema WHERE name='incidents'").Scan(&n)
}
