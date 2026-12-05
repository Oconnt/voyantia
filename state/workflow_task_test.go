package state

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkflowTaskHistorySurvivesRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "tasks.sqlite")
	s, err := OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, id := range []string{"first", "second"} {
		record := WorkflowTask{WorkflowTaskSummary: WorkflowTaskSummary{ID: id, FlowID: "flow", Status: "running", Created: now.UnixMilli()},
			Definition: json.RawMessage(`{"name":"revision 1"}`), Inputs: json.RawMessage(`{"text":"input"}`), Revision: 1}
		if err := s.CreateWorkflowTask(ctx, record, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	result := json.RawMessage(`{"status":"completed","output":{"text":"saved"}}`)
	if err := s.RecordWorkflowNode(ctx, "second", "$input", result); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishWorkflowTask(ctx, "first", "completed", "", json.RawMessage(`{}`), now); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.ExpireWorkflowTasks(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	task, err := s.GetWorkflowTask(ctx, "flow", "second")
	var nodes map[string]json.RawMessage
	if err != nil || task.Status != "failed" || task.Finished == 0 || task.Error == "" || json.Unmarshal(task.Results, &nodes) != nil || string(nodes["$input"]) != string(result) {
		t.Fatal(task, err)
	}
	items, err := s.ListWorkflowTasks(ctx, "flow", "finished", 0, 1)
	if err != nil || len(items) != 1 || items[0].ID != "second" {
		t.Fatal(items, err)
	}
	items, err = s.ListWorkflowTasks(ctx, "flow", "finished", items[0].Sequence, 1)
	if err != nil || len(items) != 1 || items[0].ID != "first" || items[0].Status != "completed" {
		t.Fatal(items, err)
	}
	if err := s.Prune(ctx, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWorkflowTask(ctx, "flow", "first"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}
