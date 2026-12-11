package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voyantia/skills"
	"voyantia/state"
)

type probeTransport func(*http.Request) (*http.Response, error)

func (f probeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDashboardModelLifecycle(t *testing.T) {
	cfg := Config{Backend: "memory", AdminToken: "admin", ControlFile: filepath.Join(t.TempDir(), "control.json"), Services: map[string]skills.Runbook{}, PrometheusURL: "http://localhost:9090"}
	saved, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := control{ctx: t.Context(), cfg: cfg, store: store, log: testLogger(), settings: saved}
	h, err := c.handler()
	if err != nil || c.settings.Running {
		t.Fatalf("cold start: %v", err)
	}
	const key = "sample-secret-key"
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	calls := 0
	http.DefaultTransport = probeTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "gateway.test" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Fatal("incorrect request destination or credentials")
		}
		status := 200
		reply := `{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`
		if calls == 3 {
			status = 401
			reply = key
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
	})
	const path = "/v1/dashboard/model"
	profile := modelProfile{Provider: "openai-compatible", Name: "local-model", BaseURL: "https://gateway.test/v1", Key: key}
	body := map[string]any{"revision": 1, "action": "test", "profile": profile}
	post := func(token string, want int) {
		t.Helper()
		w := request(h, "POST", path, token, body)
		if w.Code != want || strings.Contains(w.Body.String(), key) {
			t.Fatalf("unexpected model response: %d", w.Code)
		}
	}
	post("operator", 401)
	post("admin", 200)
	if c.settings.Revision != 1 || c.llm != nil {
		t.Fatal("probe changed configuration")
	}
	body["action"] = "save"
	post("admin", 200)
	if c.llm != nil || calls != 1 || len(c.settings.Profiles) != 1 {
		t.Fatal("save affected runtime or probed upstream")
	}
	for id := range c.settings.Profiles {
		body["id"] = id
	}
	delete(body, "profile")
	body["revision"] = 2
	body["action"] = "activate"
	post("admin", 200)
	if c.agent.Load() == nil || c.llm.Name() != profile.Name || c.settings.Running {
		t.Fatal("activation did not preserve lifecycle")
	}
	post("admin", 409)
	body["id"] = c.settings.ActiveModel
	body["revision"] = 3
	profile.Key = ""
	profile.Name = "edited-model"
	body["action"] = "save"
	body["profile"] = profile
	running := c.agent.Load()
	post("admin", 200)
	if c.agent.Load() != running || c.llm.Name() != "local-model" || calls != 2 {
		t.Fatal("edit changed active model")
	}
	body["revision"] = 4
	body["action"] = "activate"
	delete(body, "profile")
	post("admin", 502)
	if c.settings.Revision != 4 || c.agent.Load() != running {
		t.Fatal("failed activation changed runtime")
	}
	profile.BaseURL = "https://other.test/v1"
	body["action"] = "save"
	body["profile"] = profile
	post("admin", 400)
	if calls != 3 {
		t.Fatal("unexpected upstream traffic")
	}
	w := request(h, "GET", "/v1/dashboard", "admin", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), key) || !strings.Contains(w.Body.String(), profile.Name) {
		t.Fatal("invalid dashboard metadata")
	}
	info, err := os.Stat(cfg.ControlFile)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe control file")
	}
	restored, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	restarted := control{ctx: t.Context(), settings: restored, cfg: cfg}
	if err := restarted.restoreModel(); err != nil || restarted.llm.Name() != "local-model" || restored.Profiles[restored.ActiveModel].Key != key {
		t.Fatalf("restart failed: %v", err)
	}
	body["action"] = "activate"
	delete(body, "profile")
	post("admin", 200)
	if c.llm.Name() != "edited-model" || c.settings.AppliedProfile != nil || c.agent.Load() == running {
		t.Fatal("saved edits did not activate")
	}
	created := request(h, "POST", "/v1/dashboard", "admin", controlAction{Action: "create_agent", Revision: c.settings.Revision, Name: "second"})
	if created.Code != 200 {
		t.Fatal(created.Code)
	}
	var second struct {
		ID string `json:"agent_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	mainAgent := c.agent.Load()
	body["agent_id"] = second.ID
	body["revision"] = c.settings.Revision
	post("admin", 200)
	if c.agent.Load() != mainAgent || c.others[second.ID].agent.Load() == nil {
		t.Fatal("model activation targeted wrong agent")
	}
	view := request(h, "GET", "/v1/dashboard", "admin", nil)
	if strings.Contains(view.Body.String(), key) {
		t.Fatal("agent snapshot key exposed")
	}

	message := map[string]string{"message": "检查服务"}
	chatPath := "/v1/dashboard/agents/" + second.ID + "/chat"
	if w := request(h, "POST", chatPath, "operator", message); w.Code != 401 {
		t.Fatal("unexpected chat permission")
	}
	if w := request(h, "POST", "/v1/dashboard/agents/unknown/chat", "admin", message); w.Code != 404 {
		t.Fatal("unknown agent accepted")
	}
	if w := request(h, "POST", chatPath, "admin", message); w.Code != 200 || !strings.Contains(w.Body.String(), `"reply":"OK"`) {
		t.Fatalf("chat request: %d %s", w.Code, w.Body)
	}

}

func TestMiniMaxDraftProbe(t *testing.T) {
	cfg := Config{Backend: "memory", AdminToken: "admin", ControlFile: filepath.Join(t.TempDir(), "control.json")}
	settings, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := control{ctx: t.Context(), cfg: cfg, store: store, log: testLogger(), settings: settings}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	const secret = "draft-test-secret"
	profile := modelProfile{Provider: "minimax", Name: "MiniMax-M3", BaseURL: "https://minimax.test/anthropic", Key: secret}
	const thinking = `{"type":"thinking","thinking":"private reasoning","signature":"sig"}`
	for _, tc := range []struct {
		name        string
		status      int
		reply, want string
	}{
		{"visible text", 200, `{"type":"message","role":"assistant","content":[` + thinking + `,{"type":"text","text":"OK"}],"stop_reason":"end_turn"}`, `"ok":true`},
		{"truncated", 200, `{"type":"message","role":"assistant","content":[` + thinking + `],"stop_reason":"max_tokens"}`, "回复被截断"},
		{"reasoning only", 200, `{"type":"message","role":"assistant","content":[` + thinking + `],"stop_reason":"end_turn"}`, "没有返回可用正文"},
		{"quota exhausted", 429, `{"type":"error","error":{"type":"rate_limit_error","message":"已达到 Token Plan 用量上限。 (2056) draft-test-secret"}}`, "Token Plan 用量已达上限，错误码 2056"},
		{"ordinary rate limit", 429, `{"type":"error","error":{"type":"rate_limit_error","message":"request throttled"}}`, "请检查厂商限流与配额"},
		{"permission", 403, `{"type":"error","error":{"type":"permission_error","message":"draft-test-secret"}}`, "HTTP 403"},
		{"model unavailable", 404, `{"type":"error","error":{"type":"not_found_error","message":"draft-test-secret"}}`, "HTTP 404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			http.DefaultTransport = probeTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				var payload struct {
					Model     string
					MaxTokens int `json:"max_tokens"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if r.Method != "POST" || r.URL.Path != "/anthropic/v1/messages" || r.Header.Get("Authorization") != "Bearer "+secret || payload.Model != profile.Name || payload.MaxTokens != probeTokenLimit {
					t.Fatal("incorrect MiniMax probe request")
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}, "X-Should-Retry": {"false"}}, Body: io.NopCloser(strings.NewReader(tc.reply)), Request: r}, nil
			})
			w := request(h, "POST", "/v1/dashboard/model", "admin", map[string]any{"action": "test", "revision": settings.Revision, "profile": profile})
			wantStatus := http.StatusBadGateway
			if tc.name == "visible text" {
				wantStatus = http.StatusOK
			}
			body := w.Body.String()
			if calls != 1 || c.settings.Revision != settings.Revision || w.Code != wantStatus || !strings.Contains(body, tc.want) || strings.Contains(body, secret) || strings.Contains(body, "private reasoning") {
				t.Errorf("unexpected probe result (status %d, calls %d, expected %s)", w.Code, calls, tc.want)
			}
		})
	}
}
