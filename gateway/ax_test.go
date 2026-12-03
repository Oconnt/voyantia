package gateway

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voyantia/orchestration/closedloop"
	"voyantia/skills"
	"voyantia/state"
)

func TestAXGatewayAssignsOneTaskAcrossTransports(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "ax.db"))
	ax := closedloop.Config{Tenant: "ops", TimeoutMinutes: 5}
	c := control{ctx: ctx, cfg: Config{AX: &ax, Capacity: 5, WebhookToken: "intake", AdminToken: "admin", OperatorToken: "ops"},
		llm: new(hookModel), store: store, log: testLogger(), ax: &closedloop.Control{Store: store, Config: ax}, settings: controlSettings{Running: true, Revision: 3, Services: map[string]skills.Runbook{"checkout": {}}, Ingress: map[string]ingressOptions{"sre": {Webhook: true, WebSocket: true}}}}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"source":"release","id":"42","type":"message","message":"hello"}`)
	w := request(h, "POST", "/v1/gateway/webhook", "intake", raw)
	var receipt eventReceipt
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
		t.Fatal(w.Code, w.Body)
	}
	replay := c.acceptGatewayEvent(ctx, "", raw, true)
	if receipt != replay {
		t.Fatal("websocket normalization changed task owner", receipt, replay)
	}
	task, err := store.Task(ctx, receipt.ID)
	if err != nil || task.AgentID != "sre" || task.Tenant != "ops" || task.Phase != "queued" {
		t.Fatal(task, err)
	}
	var snap closedloop.Snapshot
	if err = json.Unmarshal(task.Snapshot, &snap); err != nil || snap.Revision != 3 {
		t.Fatal(snap, err)
	}
	pd := map[string]any{"event": map[string]any{"id": "pd-42", "event_type": "incident.triggered", "occurred_at": time.Now().UTC(), "data": map[string]any{"id": "ABC12", "title": "Elevated errors", "service": map[string]any{"id": "P100", "summary": "checkout"}}}}
	w = request(h, "POST", "/v1/gateway/webhook", "intake", pd)
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
		t.Fatal(w.Code, w.Body)
	}
	i, err := store.Get(ctx, receipt.ID)
	if err != nil || i.Source != "pagerduty" || i.Service != "checkout" || i.EventID != "pd-42" {
		t.Fatal(i, err)
	}
	detail := request(h, "GET", "/v1/incidents/"+receipt.ID, "ops", nil)
	if detail.Code != 200 || !strings.Contains(detail.Body.String(), `"timeline"`) {
		t.Fatal(detail.Code, detail.Body)
	}
	if _, err = store.Claim(ctx, time.Now(), time.Minute); err != state.ErrNotFound {
		t.Fatal(err)
	}
}
