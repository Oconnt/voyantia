package gateway

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	adk "google.golang.org/adk/v2/model"
	"google.golang.org/genai"
	"voyantia/orchestration/workflow"
	"voyantia/state"
)

type heldWorkflowModel struct {
	started chan struct{}
	release chan struct{}
}

func (*heldWorkflowModel) Name() string { return "task-test" }
func (m *heldWorkflowModel) GenerateContent(ctx context.Context, req *adk.LLMRequest, _ bool) iter.Seq2[*adk.LLMResponse, error] {
	return func(yield func(*adk.LLMResponse, error) bool) {
		m.started <- struct{}{}
		select {
		case <-ctx.Done():
			yield(nil, ctx.Err())
		case <-m.release:
			var in workflow.Invocation
			if err := json.Unmarshal([]byte(req.Contents[0].Parts[0].Text), &in); err != nil {
				yield(nil, err)
				return
			}
			output, _ := json.Marshal(in.Inputs)
			yield(&adk.LLMResponse{Content: genai.NewContentFromText(string(output), genai.RoleModel)}, nil)
		}
	}
}

func TestWorkflowTasksRunIndependently(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	store, err := state.OpenStore(ctx, filepath.Join(t.TempDir(), "tasks.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	m := &heldWorkflowModel{make(chan struct{}, 4), make(chan struct{})}
	sig := workflow.Signature{{Name: "text", Type: workflow.String}}
	d := workflow.Definition{Name: "Review", Nodes: []workflow.Node{{ID: "review", Name: "Reviewer", Role: "Review the input", Agent: "sre", Inputs: sig, Outputs: sig}}, Edges: []workflow.Edge{{From: workflow.InputNode, Output: "text", To: "review", Input: "text"}}}
	c := control{ctx: ctx, store: store, cfg: Config{AdminToken: "admin", Backend: "sqlite", ControlFile: filepath.Join(t.TempDir(), "control.json")}, settings: controlSettings{Revision: 1, Workflows: map[string]workflow.Definition{"one": d, "two": d}}, llm: m, log: testLogger()}
	t.Cleanup(func() { stop(); c.taskWorkers.Wait(); store.Close() })
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	const tasks = "/v1/dashboard/workflows/one/tasks"
	call := func(method, path string, data any, status int, dst any) {
		t.Helper()
		res := request(h, method, path, "admin", data)
		if res.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
		}
		if dst != nil {
			if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res := request(h, "GET", tasks, "wrong", nil); res.Code != 401 {
		t.Fatal(res.Code)
	}
	call("POST", tasks, map[string]any{"revision": 1, "inputs": map[string]int{"text": 1}}, 400, nil)
	call("POST", tasks, map[string]any{"revision": 2, "text": "stale"}, 409, nil)
	start := func(input string) string {
		t.Helper()
		requestCtx, disconnect := context.WithCancel(ctx)
		req := httptest.NewRequest("POST", tasks, strings.NewReader(`{"revision":1,"text":"`+input+`"}`)).WithContext(requestCtx)
		req.Header.Set("Authorization", "Bearer admin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		disconnect()
		var out struct{ ID string }
		if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.ID == "" {
			t.Fatal(rec.Code, rec.Body.String())
		}
		select {
		case <-m.started:
		case <-time.After(3 * time.Second):
			t.Fatal("task did not continue after request ended")
		}
		return out.ID
	}
	first, second := start("first"), start("second")
	if first == second {
		t.Fatal("shared task id")
	}
	var page struct{ Items []state.WorkflowTaskSummary }
	call("GET", tasks+"?status=running", nil, 200, &page)
	if len(page.Items) != 2 {
		t.Fatal(page)
	}
	var detail state.WorkflowTask
	call("GET", tasks+"/"+second, nil, 200, &detail)
	var live map[string]workflow.Result
	if json.Unmarshal(detail.Results, &live) != nil || live["review"].Status != "running" || string(live["review"].Inputs["text"]) != `"second"` || live["review"].InputsReconstructed {
		t.Fatal(string(detail.Results))
	}
	call("GET", "/v1/dashboard/workflows/two/tasks/"+second, nil, 404, nil)
	call("POST", "/v1/dashboard/workflows/two/tasks/"+second+"/cancel", nil, 409, nil)
	call("DELETE", "/v1/dashboard/workflows/one", workflowChange{Revision: 1}, 409, nil)
	call("POST", tasks+"/"+first+"/cancel", nil, 202, nil)
	d.Name = "Edited after submission"
	call("PUT", "/v1/dashboard/workflows/one", workflowChange{Revision: 1, Definition: &d}, 200, nil)
	close(m.release)
	c.taskWorkers.Wait()
	call("GET", tasks+"/"+first, nil, 200, &detail)
	if detail.Status != "cancelled" || json.Unmarshal(detail.Results, &live) != nil || live["review"].Status != "interrupted" || string(live["review"].Inputs["text"]) != `"first"` {
		t.Fatal(detail.Status)
	}
	call("GET", tasks+"/"+second, nil, 200, &detail)
	if detail.Status != "completed" || !strings.Contains(string(detail.Results), `"text":"second"`) || strings.Contains(string(detail.Definition), d.Name) {
		t.Fatal(detail)
	}
	call("GET", tasks+"?status=finished", nil, 200, &page)
	if len(page.Items) != 2 {
		t.Fatal(page)
	}
	call("GET", tasks+"?status=running", nil, 200, &page)
	if len(page.Items) != 0 {
		t.Fatal(page)
	}
}
