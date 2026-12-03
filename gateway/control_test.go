package gateway

import (
	"encoding/json"
	"google.golang.org/adk/v2/model"
	"net/http"
	"path/filepath"
	"testing"
	"voyantia/skills"
	"voyantia/state"
)

type dashboardModel struct{ model.LLM }

func (dashboardModel) Name() string { return "offline" }

func TestDashboardManagesRuntime(t *testing.T) {
	cfg := Config{Backend: "memory", ControlFile: filepath.Join(t.TempDir(), "control.json"), Workers: 1, Capacity: 10, AdminToken: "admin", OperatorToken: "operator", Services: map[string]skills.Runbook{}, PrometheusURL: "http://localhost:9090"}
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := loadControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := control{ctx: t.Context(), store: store, cfg: cfg, settings: saved, llm: dashboardModel{}, log: testLogger()}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	c.start()
	defer c.stop()
	if w := request(h, "GET", "/v1/dashboard", "operator", nil); w.Code != http.StatusUnauthorized {
		t.Fatal(w.Code)
	}
	apply := func(a controlAction, want int) {
		t.Helper()
		w := request(h, "POST", "/v1/dashboard", "admin", a)
		if w.Code != want {
			t.Fatalf("%s: %d %s", a.Action, w.Code, w.Body)
		}
	}
	apply(controlAction{Action: "stop", Revision: 1}, 200)
	if c.cancel != nil {
		t.Fatal("workers did not stop")
	}
	apply(controlAction{Action: "start", Revision: 1}, 409)
	skill := skills.Runbook{Owner: "sre", Runbook: "check errors", Checks: []string{"verify"}}
	apply(controlAction{Action: "save_skill", Revision: 2, Service: "api", Skill: skill}, 200)
	apply(controlAction{Action: "start", Revision: 3}, 200)
	if c.cancel == nil {
		t.Fatal("workers did not start")
	}
	apply(controlAction{Action: "restart", Revision: 4}, 200)
	apply(controlAction{Action: "storage", Revision: 5, Backend: "sqlite"}, 200)
	w := request(h, "GET", "/v1/dashboard", "admin", nil)
	var result struct {
		Config controlSettings
		Active string `json:"active_backend"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Active != "memory" || result.Config.Backend != "sqlite" {
		t.Fatalf("bad backend state: %s", w.Body)
	}
	restored, err := loadControl(cfg)
	if err != nil || restored.Services["api"].Owner != "sre" || restored.Revision != 6 {
		t.Fatalf("restore failed: %v %v", restored, err)
	}
	apply(controlAction{Action: "delete_skill", Revision: 6, Service: "api"}, 200)
	apply(controlAction{Action: "install_document", Revision: 7, Document: skills.ChangeCorrelation}, 200)
	if len(c.settings.agentDocuments()) != 1 {
		t.Fatal("existing installation behavior changed")
	}
	apply(controlAction{Action: "select_skills", Revision: 8, SelectedSkills: []string{"unknown"}}, 400)
	apply(controlAction{Action: "select_skills", Revision: 8, SelectedSkills: []string{}}, 200)
	restored, err = loadControl(cfg)
	if err != nil || len(restored.agentDocuments()) != 0 || len(restored.Documents) != 1 {
		t.Fatal("empty skill selection did not survive restart")
	}
	apply(controlAction{Action: "select_skills", Revision: 9, SelectedSkills: []string{"change-correlation"}}, 200)
	if c.settings.agentDocuments()["change-correlation"] != skills.ChangeCorrelation {
		t.Fatal("selected skill not available to agent")
	}
	apply(controlAction{Action: "remove_document", Revision: 10, Name: "change-correlation"}, 200)
	if c.settings.SelectedSkills == nil || len(c.settings.SelectedSkills) != 0 {
		t.Fatal("uninstall did not clean selection")
	}
}
