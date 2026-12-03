package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"voyantia/orchestration"
	"voyantia/skills"
	"voyantia/state"
)

func TestGatewayRoutesSharedEvents(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "queue.sqlite"))
	cfg := Config{Capacity: 4, WebhookToken: "intake", Services: map[string]skills.Runbook{"checkout": {}}}
	model := new(hookModel)
	c := control{ctx: ctx, cfg: cfg, store: store, llm: model, log: testLogger(), settings: controlSettings{
		Services: cfg.Services, Running: true,
		Additional: map[string]agentDefinition{"backup": {}},
		Ingress:    map[string]ingressOptions{"sre": {Webhook: true, WebSocket: true}, "backup": {Webhook: true}},
	}}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	const path = "/v1/gateway/webhook"
	post := func(url string, event any, code int) eventReceipt {
		t.Helper()
		w := request(h, "POST", url, "intake", event)
		if w.Code != code {
			t.Fatalf("%s expected %d, got %d: %s", url, code, w.Code, w.Body)
		}
		var result eventReceipt
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if w := request(h, "POST", path, "wrong", nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	now := time.Now().UTC().Add(-time.Minute)
	e := gatewayEvent{Type: "message", ID: "deploy-9", Source: "ci", Message: "总结此次发布", Time: now, Payload: json.RawMessage(`{"version":"v9"}`)}
	post(path+"?agent_id=%ZZ", e, 400)
	post(path+"?agentId=sre", e, 400)
	first := post(path, e, 202)
	if first.AgentID != "sre" || first.ID == "" {
		t.Fatal(first)
	}

	// Change both candidate sets after commit, then retry on the other transport.
	c.mu.Lock()
	c.settings.Running = false
	c.settings.Additional["backup"] = agentDefinition{Running: true}
	c.mu.Unlock()
	server := httptest.NewServer(h)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/gateway/stream", http.Header{"Authorization": {"Bearer intake"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	frame := func(event gatewayEvent, want int) eventReceipt {
		t.Helper()
		if err := conn.WriteJSON(event); err != nil {
			t.Fatal(err)
		}
		var receipt eventReceipt
		if err := conn.ReadJSON(&receipt); err != nil || receipt.Status != want {
			t.Fatal(receipt, err)
		}
		return receipt
	}
	if replay := frame(e, 202); replay != first {
		t.Fatalf("replay changed assignment: %v %v", first, replay)
	}
	e.ID = "deploy-10"
	frame(e, 503)
	e.AgentID = "backup"
	frame(e, 403)
	e.AgentID = "missing"
	frame(e, 404)
	e.AgentID = "sre"
	if pinned := frame(e, 202); pinned.AgentID != "sre" {
		t.Fatal(pinned)
	}
	post(path+"?agent_id=backup", e, 400)
	e.AgentID = ""
	if next := post(path, e, 202); next.AgentID != "backup" {
		t.Fatal(next)
	}
	c.mu.Lock()
	c.settings.Additional["backup"] = agentDefinition{}
	c.mu.Unlock()
	e.ID = "deploy-11"
	post(path, e, 503)
	if retry := post(path+"?agent_id=sre", e, 202); retry.AgentID != "sre" {
		t.Fatal(retry)
	}
	e.ID = "queue-full"
	post(path+"?agent_id=sre", e, 503)
	job, err := store.Get(ctx, first.ID)
	if err != nil || job.EventType != "message" || job.EventID != "deploy-9" || job.Source != "ci" || !now.Equal(job.StartedAt) {
		t.Fatal(job, err)
	}
	job, err = store.ClaimFor(ctx, "sre", time.Now(), time.Minute)
	if err != nil || job.AgentID != "sre" {
		t.Fatal(job, err)
	}
	orchestration.Process(ctx, store, job, c.runtimeFor("sre").Investigate, testLogger())
	result, err := store.Get(ctx, job.ID)
	if err != nil || result.State != "completed" || !strings.Contains(string(result.Report), "已收到") || len(model.seen) != 1 || !strings.Contains(model.seen[0], `"version":"v9"`) {
		t.Fatal(result, err, model.seen)
	}
}

func TestAlertmanagerGatewayAliases(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "queue.sqlite"))
	cfg := Config{Capacity: 10, WebhookToken: "intake", Services: map[string]skills.Runbook{"checkout": {}}}
	c := control{ctx: t.Context(), cfg: cfg, store: store, llm: new(hookModel), log: testLogger(), settings: controlSettings{Running: true, Services: cfg.Services}}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	item := map[string]any{"status": "firing", "startsAt": time.Now().UTC(), "labels": map[string]string{"service": "checkout", "alertname": "Lag"}}
	batch := map[string]any{"version": "4", "alerts": []any{item}}
	var id string
	for _, path := range []string{"/v1/gateway/webhook", "/v1/alertmanager"} {
		w := request(h, "POST", path, "intake", batch)
		var reply struct {
			IDs    []string
			Events []eventReceipt
		}
		if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.Events) != 1 || len(reply.IDs) != 1 || reply.Events[0].AgentID != "sre" || reply.IDs[0] != reply.Events[0].ID {
			t.Fatal(w.Code, w.Body)
		}
		if id != "" && id != reply.IDs[0] {
			t.Fatal("legacy redelivery created another event")
		}
		id = reply.IDs[0]
	}
	if _, err := store.ClaimFor(t.Context(), "other", time.Now(), time.Minute); !errors.Is(err, state.ErrNotFound) {
		t.Fatal(err)
	}
}
