package gateway

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"voyantia/skills"
	"voyantia/state"
)

func TestAgentRegistryLifecycle(t *testing.T) {
	cfg := Config{AdminToken: "admin", ControlFile: filepath.Join(t.TempDir(), "control.json"), Backend: "memory", Services: map[string]skills.Runbook{}}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	settings, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := control{ctx: t.Context(), cfg: cfg, store: store, log: testLogger(), llm: dashboardModel{}, settings: settings}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	defer c.stop()
	post := func(action, id, name string, want int) string {
		t.Helper()
		w := request(h, "POST", "/v1/dashboard", "admin", controlAction{Revision: c.settings.Revision, Action: action, AgentID: id, Name: name})
		if w.Code != want {
			t.Fatalf("%s returned %d: %s", action, w.Code, w.Body)
		}
		var reply struct {
			ID string `json:"agent_id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &reply)
		return reply.ID
	}
	id := post("create_agent", "", "Ops", 200)
	if id == "" || len(c.agentList()) != 2 || c.settings.Additional[id].Running {
		t.Fatal("missing stopped agent")
	}
	post("create_agent", "", "Ops", 409)
	post("edit_agent", id, "Night shift", 200)
	post("start", id, "", 200)
	if c.others[id].cancel == nil || c.cancel != nil {
		t.Fatal("wrong worker group started")
	}
	post("restart", id, "", 200)
	post("stop", id, "", 200)
	if c.others[id].cancel != nil {
		t.Fatal("worker group did not stop")
	}
	post("delete_agent", "sre", "", 200)
	w := request(h, http.MethodGet, "/v1/dashboard", "admin", nil)
	var overview struct {
		Agents map[string]struct{ Name string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &overview); err != nil || len(overview.Agents) != 1 || overview.Agents[id].Name != "Night shift" {
		t.Fatal("wrong agent list")
	}
	restored, err := loadControl(cfg)
	if err != nil || !restored.PrimaryDeleted || restored.Additional[id].Name != "Night shift" {
		t.Fatal("registry not persisted")
	}
	post("delete_agent", id, "", 200)
	if len(c.agentList()) != 0 {
		t.Fatal("last agent remained")
	}
	fresh := post("create_agent", "", "New", 200)
	if fresh == id || fresh == "sre" || len(c.agentList()) != 1 {
		t.Fatal("deleted identity reused")
	}
	post("edit_agent", "sre", "stale", 404)
}
