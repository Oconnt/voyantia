package gateway

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	adk "google.golang.org/adk/v2/model"
	"google.golang.org/genai"
	"voyantia/skills"
	"voyantia/state"
)

type assistantTestModel func(*adk.LLMRequest) string

func (assistantTestModel) Name() string { return "assistant-test" }
func (m assistantTestModel) GenerateContent(_ context.Context, req *adk.LLMRequest, _ bool) iter.Seq2[*adk.LLMResponse, error] {
	return func(yield func(*adk.LLMResponse, error) bool) {
		yield(&adk.LLMResponse{Content: genai.NewContentFromText(m(req), genai.RoleModel)}, nil)
	}
}

func TestAssistantPlansAndAppliesThroughDashboard(t *testing.T) {
	cfg := Config{AdminToken: "admin", Backend: "memory", ControlFile: filepath.Join(t.TempDir(), "control.json"), Services: map[string]skills.Runbook{}}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.Profiles = map[string]modelProfile{"private": {Provider: "openai", Name: "test", Key: "credential-never-in-context"}}
	const graph = `{"version":2,"name":"测试摘要","description":"","nodes":[{"id":"$input","type":"start","name":"开始","position":{"x":0,"y":0},"outputs":[{"name":"text","type":"string"}]},{"id":"end","type":"end","name":"结束","position":{"x":300,"y":0},"inputs":[{"name":"text","type":"string"}]}],"edges":[{"from":"$input","output":"text","to":"end","input":"text"}]}`
	next := `{"operation":"create_workflow","reply":"创建测试摘要","args":{"definition":` + graph + `}}`
	fake := assistantTestModel(func(req *adk.LLMRequest) string {
		for _, m := range req.Contents {
			for _, p := range m.Parts {
				if strings.Contains(p.Text, "credential-never-in-context") {
					t.Fatal("model saw stored secret")
				}
			}
		}
		return next
	})
	c := control{ctx: t.Context(), cfg: cfg, store: store, settings: s, llm: fake, log: testLogger()}
	handler, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	const chat = dashboard + "/assistant/chat"
	msg := map[string]string{"message": "请创建一个摘要工作流"}
	if w := request(handler, "POST", chat, "operator", msg); w.Code != 401 {
		t.Fatalf("unexpected access %d", w.Code)
	}
	page := request(handler, "GET", "/ui/assistant.html", "", nil)
	if page.Code != http.StatusSeeOther || page.Header().Get("Location") != "/ui/login.html?next=assistant" {
		t.Fatalf("page guard: %d", page.Code)
	}
	plan := func() *assistantProposal {
		t.Helper()
		w := request(handler, "POST", chat, "admin", msg)
		var answer assistantAnswer
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.Proposal == nil {
			t.Fatalf("plan %d %s", w.Code, w.Body.String())
		}
		return answer.Proposal
	}
	p := plan()
	if len(c.settings.Workflows) != 0 || p.Path != flowPath || p.Method != "POST" {
		t.Fatal("planning must not create a workflow")
	}
	if w := request(handler, p.Method, p.Path, "admin", p.Body); w.Code != 200 || len(c.settings.Workflows) != 1 {
		t.Fatalf("create %d %s", w.Code, w.Body.String())
	}
	next = `{"operation":"edit_agent","args":{"agent_id":"sre","description":"处理发布复核"}}`
	p = plan()
	if w := request(handler, p.Method, p.Path, "admin", p.Body); w.Code != 200 || c.settings.PrimaryDescription != "处理发布复核" || c.settings.primary().Name != "SRE Agent" {
		t.Fatalf("agent edit %d", w.Code)
	}
	if w := request(handler, p.Method, p.Path, "admin", p.Body); w.Code != 409 {
		t.Fatal("stale revision accepted")
	}
	var flowID string
	for id := range c.settings.Workflows {
		flowID = id
	}
	queries := 0
	c.llm = assistantTestModel(func(req *adk.LLMRequest) string {
		queries++
		if queries == 1 {
			return `{"operation":"get_workflow","id":"` + flowID + `"}`
		}
		if !strings.Contains(req.Contents[len(req.Contents)-1].Parts[0].Text, "\"definition\"") {
			t.Fatal("lookup did not read the saved graph")
		}
		return `{"operation":"reply","reply":"该工作流有开始和结束两个节点。"}`
	})
	if w := request(handler, "POST", chat, "admin", msg); w.Code != 200 || queries != 2 || !strings.Contains(w.Body.String(), "两个节点") {
		t.Fatal(w.Body.String())
	}
}

func TestAssistantRejectsUnknownOperationsAndPaths(t *testing.T) {
	for _, cmd := range []assistantCommand{{Operation: "shell"}, {Operation: "cancel_task", ID: "../../other", Task: "x"}, {Operation: "create_agent", Args: map[string]json.RawMessage{"action": json.RawMessage(`"delete_agent"`)}}, {Operation: "stop"}} {
		if _, err := assistantPlan(cmd, controlSettings{}); err == nil {
			t.Fatalf("unexpected plan for %s", cmd.Operation)
		}
	}
}
