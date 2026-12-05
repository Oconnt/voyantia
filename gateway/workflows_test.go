package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	openai "github.com/openai/openai-go/v3"
	adk "google.golang.org/adk/v2/model"
	"google.golang.org/genai"
	"voyantia/orchestration/workflow"
	"voyantia/skills"
	"voyantia/state"
)

type workflowModel struct{ t *testing.T }

func (workflowModel) Name() string { return "workflow-test" }
func (m workflowModel) GenerateContent(ctx context.Context, req *adk.LLMRequest, _ bool) iter.Seq2[*adk.LLMResponse, error] {
	return func(yield func(*adk.LLMResponse, error) bool) {
		sys := ""
		for _, p := range req.Config.SystemInstruction.Parts {
			sys += p.Text
		}
		if strings.Contains(sys, "你是只读 SRE 运维助手") {
			m.t.Error("chat persona leaked into workflow role")
		}
		var in workflow.Invocation
		if len(req.Contents) != 1 || json.Unmarshal([]byte(req.Contents[0].Parts[0].Text), &in) != nil {
			m.t.Error("expected isolated session")
			return
		}
		if strings.Contains(sys, "汇总角色") {
			if strings.Contains(sys, "分析角色") || string(in.Inputs["text"]) != `"来自分析"` {
				m.t.Error("cross-role context or incorrect mapping")
			}
		} else if !strings.Contains(sys, "分析角色") || string(in.Inputs["text"]) != `"一次业务请求"` {
			m.t.Error("incorrect role or input")
		}
		yield(&adk.LLMResponse{Content: genai.NewContentFromText(`{"text":"来自分析"}`, genai.RoleModel)}, nil)
	}
}
func TestWorkflowManagementAndExecution(t *testing.T) {
	cfg := Config{Backend: "memory", ControlFile: filepath.Join(t.TempDir(), "control.json"), AdminToken: "admin", Services: map[string]skills.Runbook{}}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfgState, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := control{ctx: t.Context(), cfg: cfg, store: store, settings: cfgState, llm: workflowModel{t}, log: testLogger()}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, token string, data any, want int) []byte {
		t.Helper()
		w := request(h, method, path, token, data)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	base := "/v1/dashboard/workflows"
	sig := workflow.Signature{{Name: "text", Type: workflow.String}}
	def := workflow.Definition{Name: "值班", Nodes: []workflow.Node{{ID: "inspect", Name: "分析", Role: "分析角色", Agent: "sre", Inputs: sig, Outputs: sig}, {ID: "report", Name: "汇总", Role: "汇总角色", Agent: "sre", Inputs: sig, Outputs: sig}},
		Edges: []workflow.Edge{{From: workflow.InputNode, Output: "text", To: "inspect", Input: "text"}, {From: "inspect", Output: "text", To: "report", Input: "text"}}}
	call("GET", base, "operator", nil, 401)
	call("POST", base, "operator", workflowChange{1, &def}, 401)
	res := call("POST", base, "admin", workflowChange{1, &def}, 200)
	var created struct{ ID string }
	if json.Unmarshal(res, &created) != nil || created.ID == "" {
		t.Fatal("missing ID")
	}
	detail := base + "/" + created.ID
	var view workflowView
	if json.Unmarshal(call("GET", base, "admin", nil, 200), &view) != nil || len(view.Items) != 1 {
		t.Fatal("missing list entry")
	}
	call("PUT", detail, "admin", workflowChange{1, &def}, 409)
	def.Description = "告警交接"
	call("PUT", detail, "admin", workflowChange{2, &def}, 200)
	restored, err := loadControl(cfg)
	if err != nil || restored.Workflows[created.ID].Description != def.Description {
		t.Fatal("not persisted", err)
	}
	call("POST", "/v1/dashboard", "admin", controlAction{Revision: 3, Action: "delete_agent", AgentID: "sre"}, 409)
	run := map[string]any{"revision": 3, "text": "一次业务请求"}
	call("POST", detail+"/run", "other", run, 401)
	body := call("POST", detail+"/run", "admin", run, 200)
	var out struct{ Results map[string]workflow.Result }
	if json.Unmarshal(body, &out) != nil || len(out.Results) != 2 || out.Results["report"].Rounds != 1 {
		t.Fatal("invalid run", string(body))
	}
	rawRun, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	streamRequest := httptest.NewRequest("POST", detail+"/run", bytes.NewReader(rawRun))
	streamRequest.Header.Set("Authorization", "Bearer admin")
	streamRequest.Header.Set("Accept", "application/x-ndjson")
	stream := httptest.NewRecorder()
	h.ServeHTTP(stream, streamRequest)
	if !stream.Flushed || stream.Header().Get("Content-Type") != "application/x-ndjson" {
		t.Fatal(stream.Code, stream.Body)
	}
	lines := strings.Split(strings.TrimSpace(stream.Body.String()), "\n")
	if len(lines) != 5 {
		t.Fatal(lines)
	}
	for i, status := range []string{"running", "completed", "running", "completed"} {
		var event struct {
			Type   string
			Result workflow.Result
		}
		if json.Unmarshal([]byte(lines[i]), &event) != nil || event.Type != "node" || event.Result.Status != status {
			t.Fatal(lines[i])
		}
	}
	if !strings.Contains(lines[4], `"type":"done"`) {
		t.Fatal(lines[4])
	}
	call("POST", "/v1/dashboard", "admin", controlAction{Revision: 3, Action: "stop", AgentID: "sre"}, 200)
	run["revision"] = 4
	call("POST", detail+"/run", "admin", run, 200)
	if c.settings.Running || c.cancel != nil {
		t.Fatal("manual workflow run started incident workers")
	}
	call("DELETE", detail, "admin", workflowChange{Revision: 4}, 200)
	call("GET", detail, "admin", nil, 404)
}

func TestStoppedWorkflowAgentsUseTheirAppliedModels(t *testing.T) {
	const base = "/v1/dashboard/workflows"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model            string
			Effort           string `json:"reasoning_effort"`
			CompletionTokens int    `json:"max_completion_tokens"`
			Messages         []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
			t.Errorf("invalid model request: %v", err)
			w.WriteHeader(400)
			return
		}
		sys := string(req.Messages[0].Content)
		answer := map[string]any{}
		switch req.Model {
		case "MiniMax-M4":
			if req.Effort != "low" || req.CompletionTokens != 4096 {
				t.Errorf("M4 workflow effort %q, completion budget %d", req.Effort, req.CompletionTokens)
			}
			if !strings.Contains(sys, "采集角色") || strings.Contains(sys, "复核角色") {
				t.Error("incorrect collector instruction")
			}
			answer["text"] = "采集结果"
		case "checker-model":
			if req.Effort != "" {
				t.Error("M4 workflow defaults leaked to another model")
			}
			var prompt string
			var in workflow.Invocation
			if json.Unmarshal(req.Messages[len(req.Messages)-1].Content, &prompt) != nil ||
				json.Unmarshal([]byte(prompt), &in) != nil || string(in.Inputs["text"]) != `"采集结果"` ||
				!strings.Contains(sys, "复核角色") || strings.Contains(sys, "采集角色") {
				t.Error("incorrect checker instruction or input")
			}
			answer["text"] = "复核结果"
			answer["verified"] = in.Round == 2
		default:
			t.Errorf("wrong applied model: %s", req.Model)
		}
		raw, _ := json.Marshal(answer)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}]}`, strconv.Quote(string(raw)))
	}))
	defer backend.Close()
	profile := func(name string) modelProfile {
		return modelProfile{Provider: "minimax", Name: name, Key: "test", BaseURL: backend.URL + "/v1"}
	}
	collector, checker := profile("MiniMax-M4"), profile("checker-model")
	sig := workflow.Signature{{Name: "text", Type: workflow.String}}
	d := workflow.Definition{Name: "模型接力", Nodes: []workflow.Node{
		{ID: "collect", Name: "采集", Role: "采集角色", Agent: "boundOpen", Inputs: sig, Outputs: sig},
		{ID: "verify", Name: "复核", Role: "复核角色", Agent: "sre", Inputs: sig,
			Outputs: workflow.Signature{{Name: "text", Type: workflow.String}, {Name: "verified", Type: workflow.Boolean}},
			Loop:    &workflow.Loop{Until: "verified", MaxRounds: 2}},
	}, Edges: []workflow.Edge{
		{From: workflow.InputNode, Output: "text", To: "collect", Input: "text"},
		{From: "collect", Output: "text", To: "verify", Input: "text"},
	}}
	var err error
	c := control{ctx: t.Context(), cfg: Config{Backend: "memory", AdminToken: "admin"}, log: testLogger(),
		settings: controlSettings{Revision: 1, Backend: "memory", ActiveModel: "checker", Profiles: map[string]modelProfile{"checker": checker, "collector": collector},
			Additional: map[string]agentDefinition{"boundOpen": {Name: "open", ModelID: "collector", Applied: &collector}, "unconfigured": {Name: "空模型"}},
			Workflows:  map[string]workflow.Definition{"savedFlow": d}}}
	c.store, err = state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.store.Close()
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	res := request(h, "POST", base+"/savedFlow/run", "admin", map[string]any{"revision": 1, "text": "采集样本"})
	var got struct{ Results map[string]workflow.Result }
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &got) != nil {
		t.Fatal(res.Code, res.Body.String())
	}
	if got.Results["verify"].Rounds != 2 || string(got.Results["verify"].Output["verified"]) != "true" || got.Results["collect"].Status != "completed" {
		t.Fatal(got.Results)
	}
	if c.cancel != nil || c.settings.Running || c.others["boundOpen"].cancel != nil || c.settings.Additional["boundOpen"].Running {
		t.Fatal("incident workers started during manual run")
	}
	if _, err := c.workflowTarget(workflow.Node{Agent: "unconfigured"}); !errors.Is(err, errWorkflowTarget) || !strings.Contains(err.Error(), "空模型") {
		t.Fatal(err)
	}
	if _, err := c.workflowTarget(workflow.Node{Agent: "deleted"}); !errors.Is(err, errWorkflowTarget) || !strings.Contains(err.Error(), "不存在") {
		t.Fatal(err)
	}
}

type failingWorkflowModel struct{ finish genai.FinishReason }

func (m failingWorkflowModel) Name() string { return "fixture" }
func (m failingWorkflowModel) GenerateContent(context.Context, *adk.LLMRequest, bool) iter.Seq2[*adk.LLMResponse, error] {
	return func(yield func(*adk.LLMResponse, error) bool) {
		if m.finish == "" {
			yield(nil, &openai.Error{StatusCode: 429, Message: "private provider response"})
			return
		}
		yield(&adk.LLMResponse{Content: genai.NewContentFromText("private truncated output", genai.RoleModel), FinishReason: m.finish}, nil)
	}
}

func TestWorkflowRunReportsSafeNodeFailure(t *testing.T) {
	for _, tc := range []struct {
		finish genai.FinishReason
		want   string
	}{{"", "HTTP 429"}, {genai.FinishReasonMaxTokens, "MAX_TOKENS"}} {
		t.Run(tc.want, func(t *testing.T) {
			var logs bytes.Buffer
			sig := workflow.Signature{{Name: "text", Type: workflow.String}}
			d := workflow.Definition{Name: "节点诊断",
				Nodes: []workflow.Node{{ID: "inspect", Name: "检查", Agent: "sre", Role: "检查输入", Inputs: sig, Outputs: sig}},
				Edges: []workflow.Edge{{From: workflow.InputNode, Output: "text", To: "inspect", Input: "text"}},
			}
			var err error
			c := control{ctx: t.Context(), cfg: Config{Backend: "memory", AdminToken: "admin"}, llm: failingWorkflowModel{tc.finish},
				settings: controlSettings{Revision: 1, Backend: "memory", Workflows: map[string]workflow.Definition{"diagnostic": d}},
				log:      slog.New(slog.NewJSONHandler(&logs, nil))}
			c.store, err = state.Open(t.Context(), "memory", "")
			if err != nil {
				t.Fatal(err)
			}
			defer c.store.Close()
			h, err := c.handler()
			if err != nil {
				t.Fatal(err)
			}
			for _, accept := range []string{"application/json", "application/x-ndjson"} {
				req := httptest.NewRequest("POST", "/v1/dashboard/workflows/diagnostic/run", strings.NewReader(`{"revision":1,"text":"private input"}`))
				req.Header.Set("Authorization", "Bearer admin")
				req.Header.Set("Accept", accept)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				var out struct {
					Error   string
					Results map[string]workflow.Result
				}
				body := strings.TrimSpace(w.Body.String())
				if accept == "application/x-ndjson" {
					if w.Code != 200 {
						t.Fatal(w.Code)
					}
					body = body[strings.LastIndexByte(body, '\n')+1:]
				} else if w.Code != 502 {
					t.Fatal(w.Code)
				}
				if err := json.Unmarshal([]byte(body), &out); err != nil {
					t.Fatal(err)
				}
				result := out.Results["inspect"]
				if result.Status != "failed" || !strings.Contains(result.Error, tc.want) || !strings.Contains(out.Error, result.Error) || strings.Contains(result.Error, "private") {
					t.Fatalf("unexpected failure: %s %s", out.Error, result.Error)
				}
				if !strings.Contains(logs.String(), tc.want) || !strings.Contains(logs.String(), `"node_id":"inspect"`) || strings.Contains(logs.String(), "private") {
					t.Fatal("missing or unsafe diagnostic log", logs.String())
				}
			}
		})
	}
}

func TestFixedLoopCustomOutputsThroughGateway(t *testing.T) {
	cfg := Config{Backend: "memory", AdminToken: "admin", ControlFile: filepath.Join(t.TempDir(), "control.json"), Services: map[string]skills.Runbook{}}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	settings, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	llm := new(hookModel)
	c := control{ctx: t.Context(), cfg: cfg, settings: settings, store: store, llm: llm, log: testLogger()}
	handler, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}

	inputs := workflow.Signature{{Name: "text", Type: workflow.String}}
	outputs := workflow.Signature{{Name: "log", Type: workflow.Array}, {Name: "summary", Type: workflow.String}}
	record := "log"
	def := workflow.Definition{Version: 2, Name: "循环输出", Nodes: []workflow.Node{
		{ID: workflow.InputNode, Type: workflow.Start, Position: &workflow.Position{}, Name: "开始", Outputs: inputs},
		{ID: "discuss", Type: workflow.Feedback, Position: &workflow.Position{}, Name: "同名", Inputs: inputs, Outputs: outputs,
			Loop: &workflow.Loop{Mode: "fixed", MaxRounds: 2, RecordField: &record, Members: []workflow.LoopMember{{Name: "同名", Role: "讨论", Agent: "sre"}}}},
		{ID: "end", Type: workflow.End, Position: &workflow.Position{}, Name: "结束", Inputs: outputs},
	}, Edges: []workflow.Edge{
		{From: workflow.InputNode, Output: "text", To: "discuss", Input: "text"},
		{From: "discuss", Output: "summary", To: "end", Input: "summary"},
		{From: "discuss", Output: "log", To: "end", Input: "log"},
	}}
	base := "/v1/dashboard/workflows"
	res := request(handler, "POST", base, "admin", workflowChange{settings.Revision, &def})
	var saved struct {
		ID       string
		Revision uint64
	}
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &saved) != nil {
		t.Fatal(res.Code, res.Body.String())
	}
	res = request(handler, "POST", base+"/"+saved.ID+"/run", "admin", map[string]any{"revision": saved.Revision, "text": "讨论材料"})
	var run struct{ Results map[string]workflow.Result }
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &run) != nil {
		t.Fatal(res.Code, res.Body.String())
	}
	end := run.Results["end"]
	var turns []workflow.RoundRecord
	if end.Status != "completed" || string(end.Output["summary"]) != `"已收到"` || json.Unmarshal(end.Output["log"], &turns) != nil || len(turns) != 2 || len(llm.seen) != 3 {
		t.Fatal(run.Results, llm.seen)
	}
	var in workflow.Invocation
	if err := json.Unmarshal([]byte(llm.seen[2]), &in); err != nil || len(in.History) != 2 || in.History[1].Statements[0].Text != "已收到" {
		t.Fatal("output member did not see the full transcript", err)
	}
}
