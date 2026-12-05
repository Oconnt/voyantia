package state

import (
	"context"
	"encoding/json"
	"time"
)

// WorkflowTaskBackend stores manual workflow runs separately from incident tasks.
type WorkflowTaskBackend interface {
	CreateWorkflowTask(context.Context, WorkflowTask, time.Time) error
	RecordWorkflowNode(context.Context, string, string, json.RawMessage) error
	FinishWorkflowTask(context.Context, string, string, string, json.RawMessage, time.Time) error
	ListWorkflowTasks(ctx context.Context, flowID, filter string, before int64, limit int) ([]WorkflowTaskSummary, error)
	GetWorkflowTask(ctx context.Context, flowID, id string) (WorkflowTask, error)
	ExpireWorkflowTasks(context.Context, time.Time) error
}

type WorkflowTaskSummary struct {
	Sequence int64  `json:"sequence"`
	ID       string `json:"id"`
	FlowID   string `json:"workflow_id"`
	Status   string `json:"status"`
	Created  int64  `json:"created_at"`
	Finished int64  `json:"finished_at,omitempty"`
}

type WorkflowTask struct {
	WorkflowTaskSummary
	Revision   uint64          `json:"revision"`
	Definition json.RawMessage `json:"definition"`
	Inputs     json.RawMessage `json:"inputs"`
	Results    json.RawMessage `json:"results"`
	Error      string          `json:"error,omitempty"`
}

const workflowTaskSchema = `
CREATE TABLE workflow_tasks (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, workflow_id TEXT NOT NULL,
 status TEXT NOT NULL, created_at INTEGER NOT NULL, finished_at INTEGER NOT NULL DEFAULT 0,
 deadline INTEGER NOT NULL, revision INTEGER NOT NULL, definition TEXT NOT NULL,
 inputs TEXT NOT NULL, results TEXT NOT NULL DEFAULT '{}', error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX workflow_tasks_list ON workflow_tasks(workflow_id,seq DESC);
CREATE INDEX workflow_tasks_deadline ON workflow_tasks(deadline) WHERE status='running';
PRAGMA user_version=5;`

func (s *Store) CreateWorkflowTask(ctx context.Context, t WorkflowTask, deadline time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO workflow_tasks
		(id,workflow_id,status,created_at,deadline,revision,definition,inputs) VALUES (?,?,?,?,?,?,?,?)`,
		t.ID, t.FlowID, t.Status, t.Created, deadline.UnixMilli(), t.Revision, string(t.Definition), string(t.Inputs))
	return err
}

func (s *Store) RecordWorkflowNode(ctx context.Context, id, node string, result json.RawMessage) error {
	_, err := s.db.ExecContext(ctx, "UPDATE workflow_tasks SET results=json_set(results,?,json(?)) WHERE id=? AND status='running'", "$."+node, string(result), id)
	return err
}

func (s *Store) FinishWorkflowTask(ctx context.Context, id, status, reason string, results json.RawMessage, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_tasks SET status=?,error=?,results=?,finished_at=?
		WHERE id=? AND status='running'`, status, reason, string(results), at.UnixMilli(), id)
	return err
}

// A process that died without finalizing its runs cannot leave them active forever.
// Use their deadline so one gateway never interrupts another gateway's live work.
func (s *Store) ExpireWorkflowTasks(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_tasks SET status='failed',finished_at=deadline,
		error='任务超过执行期限或执行服务已中断' WHERE status='running' AND deadline<?`, now.UnixMilli())
	return err
}

const workflowTaskColumns = "seq,id,workflow_id,status,created_at,finished_at"

func (s *Store) GetWorkflowTask(ctx context.Context, flowID, id string) (WorkflowTask, error) {
	var t WorkflowTask
	var definition, inputs, results string
	err := s.db.QueryRowContext(ctx, "SELECT "+workflowTaskColumns+",revision,definition,inputs,results,error FROM workflow_tasks WHERE workflow_id=? AND id=?", flowID, id).
		Scan(&t.Sequence, &t.ID, &t.FlowID, &t.Status, &t.Created, &t.Finished, &t.Revision, &definition, &inputs, &results, &t.Error)
	t.Definition, t.Inputs, t.Results = json.RawMessage(definition), json.RawMessage(inputs), json.RawMessage(results)
	return t, err
}

func (s *Store) ListWorkflowTasks(ctx context.Context, flowID, filter string, before int64, limit int) ([]WorkflowTaskSummary, error) {
	query := "SELECT " + workflowTaskColumns + " FROM workflow_tasks WHERE workflow_id=?"
	args := []any{flowID}
	switch filter {
	case "running":
		query += " AND status='running'"
	case "finished":
		query += " AND status<>'running'"
	}
	if before > 0 {
		query += " AND seq<?"
		args = append(args, before)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY seq DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []WorkflowTaskSummary{}
	for rows.Next() {
		var t WorkflowTaskSummary
		if err := rows.Scan(&t.Sequence, &t.ID, &t.FlowID, &t.Status, &t.Created, &t.Finished); err != nil {
			return nil, err
		}
		items = append(items, t)
	}
	return items, rows.Err()
}
