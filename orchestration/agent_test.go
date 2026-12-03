package orchestration

import (
	"context"
	"iter"
	"strings"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"voyantia/skills"
)

type testModel func(*model.LLMRequest) *genai.Content

func (testModel) Name() string { return "test" }

func (m testModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: m(req)}, nil)
	}
}

func TestAgentReturnsSnapshotEvidenceToModel(t *testing.T) {
	catalog, err := skills.Load("")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	llm := testModel(func(req *model.LLMRequest) *genai.Content {
		calls++
		if calls == 1 {
			return &genai.Content{Role: "model", Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{Name: "get_incident_evidence", Args: map[string]any{
					"service": "checkout", "minutes": float64(15),
				}},
			}}}
		}
		content := req.Contents[len(req.Contents)-1]
		response := content.Parts[0].FunctionResponse
		if response == nil || response.Name != "get_incident_evidence" {
			t.Fatalf("缺少排障工具响应: %+v", content)
		}
		data, ok := response.Response["data"].(map[string]any)
		if !ok || data["source"] != "demo" {
			t.Fatalf("工具响应缺少演练证据: %+v", response.Response)
		}
		observations, ok := data["observations"].([]any)
		if !ok || len(observations) != 2 {
			t.Fatalf("15 分钟窗口应包含 2 条证据: %+v", data)
		}
		return genai.NewContentFromText("演练报告", genai.RoleModel)
	})

	tools, err := skills.CatalogTools(catalog)
	if err != nil {
		t.Fatal(err)
	}
	onCall, err := NewAgent(DefaultOnCallConfig(llm, tools...))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := runner.NewInMemory("test", onCall)
	if err != nil {
		t.Fatal(err)
	}
	var report strings.Builder
	for event, err := range engine.Run(t.Context(), "operator", "incident",
		genai.NewContentFromText("排查 checkout", genai.RoleUser), agent.RunConfig{MaxLLMCalls: 3}) {
		if err != nil {
			t.Fatal(err)
		}
		if event.IsFinalResponse() && event.Content != nil {
			for _, part := range event.Content.Parts {
				report.WriteString(part.Text)
			}
		}
	}
	if calls != 2 || report.String() != "演练报告" {
		t.Fatalf("模型调用 %d 次，报告 %q", calls, report.String())
	}
}

func TestAgentWithOneInjectedTool(t *testing.T) {
	catalog, err := skills.Load("")
	if err != nil {
		t.Fatal(err)
	}
	loki, err := skills.NewLoki("https://loki.example.test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	logs, err := skills.LokiTool(catalog, loki)
	if err != nil {
		t.Fatal(err)
	}
	custom, err := functiontool.New(functiontool.Config{Name: "lookup_deploy", Description: "Lookup deployment"}, func(agent.Context, struct{}) (string, error) { return "release", nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, injected := range []tool.Tool{logs, custom} {
		t.Run(injected.Name(), func(t *testing.T) {
			llm := testModel(func(req *model.LLMRequest) *genai.Content {
				var instructions strings.Builder
				if sys := req.Config.SystemInstruction; sys != nil {
					for _, part := range sys.Parts {
						instructions.WriteString(part.Text)
					}
				}
				if !strings.Contains(instructions.String(), "Use the configured inspection tool.") || strings.Contains(instructions.String(), "值班 SRE") {
					t.Fatalf("unexpected instruction: %q", instructions.String())
				}
				if len(req.Tools) != 1 || req.Tools[injected.Name()] == nil {
					t.Errorf("unexpected registered tools: %v", req.Tools)
				}
				return genai.NewContentFromText("ok", genai.RoleModel)
			})
			a, err := NewAgent(llmagent.Config{Name: "custom_agent", Model: llm, Instruction: "Use the configured inspection tool.", Tools: []tool.Tool{injected}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := GenerateReport(t.Context(), a, "inspect service", 1); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChatUsesAgentSkillsAndRoleHistory(t *testing.T) {
	for _, skill := range []string{"metrics-only", "logs-only"} {
		t.Run(skill, func(t *testing.T) {
			history := []ChatTurn{{Question: "上个问题", Reply: "上个回复"}}
			llm := testModel(func(req *model.LLMRequest) *genai.Content {
				if !strings.Contains(req.Config.SystemInstruction.Parts[0].Text, skill) {
					t.Fatal("selected skill missing")
				}
				if len(req.Contents) != 3 || req.Contents[0].Parts[0].Text != history[0].Question || req.Contents[1].Role != "model" || req.Contents[1].Parts[0].Text != history[0].Reply || req.Contents[2].Parts[0].Text != "继续" {
					t.Fatalf("incorrect chat history: %+v", req.Contents)
				}
				return genai.NewContentFromText("回复", genai.RoleModel)
			})
			a, err := NewSREAgent(llm, SREConfig{Documents: map[string]string{"selected": skill}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			reply, err := a.Chat(t.Context(), history, "继续")
			if err != nil || reply != "回复" {
				t.Fatal(reply, err)
			}
		})
	}
}
