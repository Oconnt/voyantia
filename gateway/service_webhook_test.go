package gateway

import (
	"context"
	"encoding/json"
	"iter"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	adk "google.golang.org/adk/v2/model"
	"google.golang.org/genai"
	"voyantia/skills"
	"voyantia/state"
)

type hookModel struct{ seen []string }

func (*hookModel) Name() string { return "hook-test" }
func (m *hookModel) GenerateContent(_ context.Context, r *adk.LLMRequest, _ bool) iter.Seq2[*adk.LLMResponse, error] {
	return func(yield func(*adk.LLMResponse, error) bool) {
		m.seen = append(m.seen, r.Contents[len(r.Contents)-1].Parts[0].Text)
		yield(&adk.LLMResponse{Content: genai.NewContentFromText("已收到", genai.RoleModel)}, nil)
	}
}
func TestCustomServiceWebhook(t *testing.T) {
	cfg := Config{Capacity: 10, ControlFile: filepath.Join(t.TempDir(), "control.json"), Backend: "memory", Services: map[string]skills.Runbook{}, AdminToken: "admin"}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	llm := new(hookModel)
	c := control{ctx: t.Context(), cfg: cfg, settings: saved, store: store, llm: llm, log: testLogger()}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("test", 10)
	req := controlAction{Action: "create_hook", AgentID: "sre", Service: "release", Revision: 1, Hook: &hookInput{Token: key, Prompt: "发布 {release.version}"}}
	post := func(path, token string, body any, code int) string {
		t.Helper()
		w := request(h, "POST", path, token, body)
		if w.Code != code {
			t.Fatalf("expected %d, got %d: %s", code, w.Code, w.Body)
		}
		return w.Body.String()
	}
	post("/v1/dashboard", "admin", req, 200)
	path := "/v1/agents/sre/webhook/release"
	data := map[string]any{"release": map[string]string{"version": "v2"}, "unselected": "private"}
	post(path, "wrong", data, 401)
	post(path, key, map[string]string{}, 422)
	if !strings.Contains(post(path, key, data, 200), "已收到") || len(llm.seen) != 1 || !strings.Contains(llm.seen[0], `发布 "v2"`) || strings.Contains(llm.seen[0], "private") {
		t.Fatal("template routing failed")
	}
	queuedPath := "/v1/gateway/services/sre/release"
	post(queuedPath, "wrong", data, 401)
	var first eventReceipt
	for range 2 {
		req := httptest.NewRequest("POST", queuedPath, strings.NewReader(`{"release":{"version":"v2"},"unselected":"private"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Idempotency-Key", "release-2")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var reply eventReceipt
		if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.AgentID != "sre" || reply.ID == "" {
			t.Fatal(w.Code, w.Body)
		}
		if first.ID != "" && reply != first {
			t.Fatal(reply, first)
		}
		first = reply
	}
	job, err := store.(state.RoutedBackend).ClaimFor(t.Context(), "sre", time.Now(), time.Minute)
	if err != nil || job.EventType != "message" || strings.Contains(job.Message, "private") || !strings.Contains(job.Message, `发布 "v2"`) || len(llm.seen) != 1 {
		t.Fatal(job, err)
	}
	public, _ := json.Marshal(c.settings.public())
	if strings.Contains(string(public), key) || strings.Contains(string(public), "token_hash") {
		t.Fatal("credential disclosed")
	}
	req.Action = "update_hook"
	req.Revision = 2
	req.Hook.Token = ""
	req.Hook.AllowPrompt = true
	post("/v1/dashboard", "admin", req, 200)
	post(path, key, map[string]any{"prompt": "总结 {release.version}", "payload": data}, 200)
	if !strings.Contains(llm.seen[1], `总结 "v2"`) {
		t.Fatal("request prompt not applied")
	}
	post(path, key, data, 400)
	req.Action = "delete_hook"
	req.Revision = 3
	post("/v1/dashboard", "admin", req, 200)
	post(path, key, data, 401)
}
