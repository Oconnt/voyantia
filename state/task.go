// Package state keeps the control-plane ledger outside disposable runtimes.
package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// TaskSeed is supplied only by the trusted scheduler. Snapshot contains no upstream credentials.
type TaskSeed struct {
	Tenant   string
	Snapshot json.RawMessage
	Deadline time.Time
}

type ActionReceipt struct {
	ID      string    `json:"id"`
	UID     string    `json:"resource_uid"`
	Version string    `json:"resource_version"`
	Image   string    `json:"observed_image"`
	At      time.Time `json:"at"`
}
type Task struct {
	RuntimeRestarts int             `json:"runtime_restarts,omitempty"`
	ModelCalls      int             `json:"model_calls,omitempty"`
	HoldWorkspace   bool            `json:"hold_workspace,omitempty"`
	CancelledAt     *time.Time      `json:"cancelled_at,omitempty"`
	ActionReceipt   *ActionReceipt  `json:"action_receipt,omitempty"`
	ID              string          `json:"id"`
	AgentID         string          `json:"agent_id"`
	Tenant          string          `json:"tenant"`
	Version         int64           `json:"version"`
	Phase           string          `json:"phase"`
	Sandbox         string          `json:"sandbox"`
	Generation      int             `json:"generation"`
	InstanceID      string          `json:"instance_id,omitempty"`
	Snapshot        json.RawMessage `json:"snapshot"`
	Deadline        time.Time       `json:"deadline"`
	Checkpoint      json.RawMessage `json:"checkpoint,omitempty"`
	Digest          string          `json:"checkpoint_digest,omitempty"`
	Approval        *Approval       `json:"approval,omitempty"`
	Action          string          `json:"action,omitempty"`
	Outcome         string          `json:"outcome,omitempty"`
	Evidence        json.RawMessage `json:"evidence,omitempty"`
	ReportDigest    string          `json:"report_digest,omitempty"`
	Report          json.RawMessage `json:"report,omitempty"`
	Verification    []Observation   `json:"verification,omitempty"`
}

// Read tasks saved before the executor abstraction.
func (t *Task) UnmarshalJSON(data []byte) error {
	type taskData Task
	var v struct {
		taskData
		PodUID string `json:"pod_uid,omitempty"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*t = Task(v.taskData)
	if t.InstanceID == "" {
		t.InstanceID = v.PodUID
	}
	return nil
}

type Observation struct {
	At          time.Time `json:"at"`
	Rate        *float64  `json:"request_rate,omitempty"`
	ErrorRatio  *float64  `json:"error_ratio,omitempty"`
	TargetReady bool      `json:"target_ready"`
	Pass        bool      `json:"pass"`
}
type Approval struct {
	ID        string    `json:"id"`
	Digest    string    `json:"digest"`
	Expires   time.Time `json:"expires"`
	Decision  string    `json:"decision,omitempty"`
	Actor     string    `json:"actor,omitempty"`
	DecidedAt time.Time `json:"decided_at,omitempty"`
}
type Delivery struct {
	TaskID   string `json:"task_id"`
	Channel  string `json:"channel"`
	Key      string `json:"key"`
	State    string `json:"state"`
	Attempts int    `json:"attempts"`
	Receipt  string `json:"receipt,omitempty"`
}
type Milestone struct {
	At         time.Time `json:"at"`
	Phase      string    `json:"phase"`
	Sandbox    string    `json:"sandbox"`
	Generation int       `json:"generation"`
	Action     string    `json:"action,omitempty"`
}
type TaskBackend interface {
	RecordObservation(context.Context, Task, string, json.RawMessage, time.Time) (json.RawMessage, error)
	Observations(context.Context, string, int) (map[string]json.RawMessage, error)
	History(context.Context, string) ([]Milestone, error)
	PhaseDurations(context.Context) ([]PhaseDuration, error)
	TaskCounts(context.Context) (map[string]map[string]int, error)
	RoutedBackend
	BindTenant(context.Context, string) error
	EnqueueTasks(context.Context, []Event, []TaskSeed, time.Time, int) error
	Task(context.Context, string) (Task, error)
	DueTasks(context.Context, time.Time, int) ([]Task, error)
	PostponeTask(context.Context, Task, time.Time) error
	ReserveTask(context.Context, Task, time.Time, int) error
	SaveTask(context.Context, Task, time.Time, []string) error
	Deliveries(context.Context, string) ([]Delivery, error)
	RetryDelivery(context.Context, string, string, time.Time) error
	MarkDelivery(context.Context, Delivery, string) error
	ClaimDelivery(context.Context, time.Time, time.Duration) (Delivery, error)
	FinishDelivery(context.Context, Delivery, time.Time, bool, string) error
}

const taskSchema = `
CREATE TABLE ax_tasks(
 id TEXT PRIMARY KEY REFERENCES incidents(id) ON DELETE CASCADE,
 version INTEGER NOT NULL, due INTEGER NOT NULL, document TEXT NOT NULL
);
CREATE INDEX ax_tasks_due ON ax_tasks(due,id);
CREATE TABLE ax_deliveries(
 task_id TEXT NOT NULL REFERENCES ax_tasks(id) ON DELETE CASCADE,
 channel TEXT NOT NULL, key TEXT PRIMARY KEY, state TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
 due INTEGER NOT NULL, receipt TEXT NOT NULL DEFAULT ''
);
CREATE INDEX ax_outbox_due ON ax_deliveries(state,due);
PRAGMA user_version=3;`

func (s *Store) EnqueueTasks(ctx context.Context, jobs []Event, seeds []TaskSeed, now time.Time, capacity int) error {
	if len(seeds) != len(jobs) {
		return errors.New("one task snapshot required per event")
	}
	return s.enqueue(ctx, jobs, seeds, now, capacity)
}
func insertTask(ctx context.Context, tx *sql.Tx, e Event, seed TaskSeed, now time.Time) error {
	if len(e.ID) != 64 || seed.Tenant == "" || e.AgentID == "" || !json.Valid(seed.Snapshot) || !seed.Deadline.After(now) {
		return errors.New("invalid task snapshot")
	}
	t := Task{ID: e.ID, AgentID: e.AgentID, Tenant: seed.Tenant, Snapshot: seed.Snapshot, Deadline: seed.Deadline, Version: 1, Generation: 1, Phase: "queued", Sandbox: "pending"}
	body, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO ax_tasks(id,version,due,document) VALUES (?,?,?,?)", e.ID, t.Version, now.UnixMilli(), string(body))
	if err != nil {
		return err
	}
	return recordMilestone(ctx, tx, t, now.UnixMilli())
}

func readTask(r scanner) (Task, error) {
	var t Task
	var raw string
	if err := r.Scan(&raw); err != nil {
		return t, err
	}
	err := json.Unmarshal([]byte(raw), &t)
	return t, err
}
func (s *Store) Task(ctx context.Context, id string) (Task, error) {
	return readTask(s.db.QueryRowContext(ctx, "SELECT document FROM ax_tasks WHERE id=?", id))
}
func (s *Store) DueTasks(ctx context.Context, now time.Time, limit int) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT document FROM ax_tasks WHERE due>=0 AND due<=? ORDER BY due,id LIMIT ?", now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Task
	for rows.Next() {
		t, err := readTask(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, t)
	}
	return result, rows.Err()
}

// SaveTask compares the revision, updates the public incident and enqueues all delivery intents in one commit.
func (s *Store) SaveTask(ctx context.Context, t Task, next time.Time, channels []string) error {
	return s.saveTask(ctx, t, next, channels, 0)
}
func (s *Store) PostponeTask(ctx context.Context, t Task, next time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE ax_tasks SET due=? WHERE id=? AND version=?", next.UnixMilli(), t.ID, t.Version)
	return err
}
func (s *Store) ReserveTask(ctx context.Context, t Task, next time.Time, quota int) error {
	return s.saveTask(ctx, t, next, nil, quota)
}
func (s *Store) saveTask(ctx context.Context, t Task, next time.Time, channels []string, quota int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if quota > 0 {
		var count int
		err = tx.QueryRowContext(ctx, `SELECT count(*) FROM ax_tasks WHERE id<>? AND json_extract(document,'$.sandbox') IN ('starting','running','resuming','suspending','terminating')`, t.ID).Scan(&count)
		if err != nil {
			return err
		}
		if count >= quota {
			return ErrQueueFull
		}
	}
	version := t.Version
	t.Version++
	body, err := json.Marshal(t)
	if err != nil {
		return err
	}
	due := next.UnixMilli()
	if next.IsZero() {
		due = -1
	}
	res, err := tx.ExecContext(ctx, "UPDATE ax_tasks SET version=?,due=?,document=? WHERE id=? AND version=?", t.Version, due, string(body), t.ID, version)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrLeaseLost
	}
	status := "running"
	if t.Phase == "queued" {
		status = "queued"
	}
	if t.Phase == "closed" {
		status = "completed"
		if !json.Valid(t.Report) {
			return errors.New("cannot close without durable report")
		}
	}
	now := time.Now().UTC().UnixMilli()
	_, err = tx.ExecContext(ctx, "UPDATE incidents SET state=?,evidence=?,report=?,updated_at=? WHERE id=?", status, string(t.Evidence), string(t.Report), now, t.ID)
	if err != nil {
		return err
	}
	for _, ch := range channels {
		key := t.ID + "/v1/" + ch
		if ch == "approval" {
			if t.Approval == nil {
				return errors.New("missing approval")
			}
			key = t.Approval.ID + "/approval"
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO ax_deliveries(task_id,channel,key,state,due) VALUES(?,?,?,'pending',?) ON CONFLICT(key) DO NOTHING", t.ID, ch, key, now)
		if err != nil {
			return err
		}
	}
	if err = recordMilestone(ctx, tx, t, now); err != nil {
		return err
	}
	return tx.Commit()
}

const deliveryFields = "task_id,channel,key,state,attempts,receipt"

func scanDelivery(r scanner) (Delivery, error) {
	var d Delivery
	err := r.Scan(&d.TaskID, &d.Channel, &d.Key, &d.State, &d.Attempts, &d.Receipt)
	return d, err
}
func (s *Store) Deliveries(ctx context.Context, id string) ([]Delivery, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+deliveryFields+" FROM ax_deliveries WHERE task_id=? ORDER BY key", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Delivery{}
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *Store) ClaimDelivery(ctx context.Context, now time.Time, lease time.Duration) (Delivery, error) {
	return scanDelivery(s.db.QueryRowContext(ctx, `UPDATE ax_deliveries SET state='sending', attempts=attempts+1, due=?
WHERE key=(SELECT key FROM ax_deliveries WHERE state IN ('pending','sending') AND due<=? ORDER BY due,key LIMIT 1) RETURNING `+deliveryFields, now.Add(lease).UnixMilli(), now.UnixMilli()))
}
func (s *Store) FinishDelivery(ctx context.Context, d Delivery, now time.Time, ok bool, receipt string) error {
	status := "pending"
	if ok {
		status = "delivered"
	} else if d.Attempts >= 8 {
		status = "needs_operator"
	}
	res, err := s.db.ExecContext(ctx, "UPDATE ax_deliveries SET state=?,receipt=CASE WHEN ? THEN ? ELSE receipt END,due=? WHERE key=? AND attempts=? AND state='sending'", status, ok, receipt, now.Add(time.Duration(min(d.Attempts, 8)*d.Attempts)*time.Second).UnixMilli(), d.Key, d.Attempts)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("outbox: %w", ErrLeaseLost)
	}
	return nil
}

func (s *Store) RetryDelivery(ctx context.Context, id, channel string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, "UPDATE ax_deliveries SET state='pending',due=? WHERE task_id=? AND channel=? AND state='needs_operator'", now.UnixMilli(), id, channel)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotRetryable
	}
	return err
}

// Unfinished work must keep its original executor and workspace across restarts.
func (s *Store) CheckExecutionBackend(ctx context.Context, backend, location string) error {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM ax_tasks WHERE due>=0 AND (coalesce(json_extract(document,'$.snapshot.backend'),'k8s')<>? OR coalesce(json_extract(document,'$.snapshot.backend_location'),?)<>?) LIMIT 1`, backend, location, location).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("task %s still belongs to the previous execution backend; finish cleanup there before switching", id)
}

// A controller database belongs to one tenant, including the incident query and outbox surfaces.
func (s *Store) BindTenant(ctx context.Context, tenant string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS ax_owner (id INTEGER PRIMARY KEY CHECK(id=1), tenant TEXT NOT NULL)"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO ax_owner VALUES(1,?) ON CONFLICT DO NOTHING", tenant); err != nil {
		return err
	}
	var owner string
	if err = tx.QueryRowContext(ctx, "SELECT tenant FROM ax_owner WHERE id=1").Scan(&owner); err != nil {
		return err
	}
	if owner != tenant {
		return errors.New("AX database belongs to a different tenant")
	}
	return tx.Commit()
}

func (s *Store) MarkDelivery(ctx context.Context, d Delivery, marker string) error {
	res, err := s.db.ExecContext(ctx, "UPDATE ax_deliveries SET receipt=? WHERE key=? AND state='sending' AND attempts=? AND receipt=?", marker, d.Key, d.Attempts, d.Receipt)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrLeaseLost
	}
	return err
}

const taskHistorySchema = `
CREATE TABLE ax_history(seq INTEGER PRIMARY KEY,id TEXT NOT NULL REFERENCES ax_tasks(id) ON DELETE CASCADE,at INTEGER NOT NULL,phase TEXT NOT NULL,sandbox TEXT NOT NULL,generation INTEGER NOT NULL,action TEXT NOT NULL);
CREATE INDEX ax_history_task ON ax_history(id,seq);
CREATE TABLE ax_observations(id TEXT NOT NULL REFERENCES ax_tasks(id) ON DELETE CASCADE,generation INTEGER NOT NULL,kind TEXT NOT NULL,at INTEGER NOT NULL,body TEXT NOT NULL,PRIMARY KEY(id,generation,kind));
PRAGMA user_version=4;`

func recordMilestone(ctx context.Context, tx *sql.Tx, t Task, at int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO ax_history(id,at,phase,sandbox,generation,action) SELECT ?,?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM (SELECT phase,sandbox,generation,action FROM ax_history WHERE id=? ORDER BY seq DESC LIMIT 1) WHERE phase=? AND sandbox=? AND generation=? AND action=?)`, t.ID, at, t.Phase, t.Sandbox, t.Generation, t.Action, t.ID, t.Phase, t.Sandbox, t.Generation, t.Action)
	return err
}
func (s *Store) History(ctx context.Context, id string) ([]Milestone, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT at,phase,sandbox,generation,action FROM ax_history WHERE id=? ORDER BY seq", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Milestone
	for rows.Next() {
		var m Milestone
		var ms int64
		if err = rows.Scan(&ms, &m.Phase, &m.Sandbox, &m.Generation, &m.Action); err != nil {
			return nil, err
		}
		m.At = time.UnixMilli(ms).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}
func (s *Store) RecordObservation(ctx context.Context, t Task, kind string, raw json.RawMessage, at time.Time) (json.RawMessage, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO ax_observations(id,generation,kind,at,body) SELECT id,?,?,?,? FROM ax_tasks WHERE id=? AND json_extract(document,'$.generation')=? AND json_extract(document,'$.phase') IN ('diagnosing','planning') ON CONFLICT DO NOTHING`, t.Generation, kind, at.UnixMilli(), string(raw), t.ID, t.Generation)
	if err != nil {
		return nil, err
	}
	var body string
	if err = tx.QueryRowContext(ctx, "SELECT body FROM ax_observations WHERE id=? AND generation=? AND kind=?", t.ID, t.Generation, kind).Scan(&body); err != nil {
		return nil, err
	}
	return json.RawMessage(body), tx.Commit()
}
func (s *Store) Observations(ctx context.Context, id string, gen int) (map[string]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT kind,body FROM ax_observations WHERE id=? AND generation=?", id, gen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var kind, body string
		if err = rows.Scan(&kind, &body); err != nil {
			return nil, err
		}
		out[kind] = json.RawMessage(body)
	}
	return out, rows.Err()
}
func (s *Store) TaskCounts(ctx context.Context) (map[string]map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT 'phase',json_extract(document,'$.phase'),count(*) FROM ax_tasks GROUP BY 2 UNION ALL SELECT 'sandbox',json_extract(document,'$.sandbox'),count(*) FROM ax_tasks GROUP BY 2 UNION ALL SELECT 'delivery',state,count(*) FROM ax_deliveries GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]map[string]int{}
	for rows.Next() {
		var k, v string
		var n int
		if err = rows.Scan(&k, &v, &n); err != nil {
			return nil, err
		}
		if counts[k] == nil {
			counts[k] = map[string]int{}
		}
		counts[k][v] = n
	}
	return counts, rows.Err()
}

type PhaseDuration struct {
	Phase   string
	Seconds float64
	Count   int
}

// Collapse sandbox-only revisions into the enclosing task phase. A reopened
// provisioning phase represents the next generation and is measured separately.
func (s *Store) PhaseDurations(ctx context.Context) ([]PhaseDuration, error) {
	rows, err := s.db.QueryContext(ctx, `WITH changes AS (
 SELECT *,lag(phase) OVER(PARTITION BY id ORDER BY seq) AS prev FROM ax_history),
 phases AS (SELECT phase,at,lead(at) OVER(PARTITION BY id ORDER BY seq) AS until FROM changes WHERE prev IS NULL OR prev<>phase)
 SELECT phase,sum(max(until-at,0))/1000.0,count(*) FROM phases WHERE until IS NOT NULL GROUP BY phase`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []PhaseDuration
	for rows.Next() {
		var item PhaseDuration
		if err = rows.Scan(&item.Phase, &item.Seconds, &item.Count); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
