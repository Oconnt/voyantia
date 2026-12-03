package gateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"voyantia/skills"
	"voyantia/state"
)

func TestAgentIngressIsolation(t *testing.T) {
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := Config{Backend: "memory", ControlFile: filepath.Join(t.TempDir(), "control.json"), Capacity: 20, AdminToken: "admin", WebhookToken: "webhook", Services: map[string]skills.Runbook{"checkout": {}}}
	c := control{ctx: t.Context(), cfg: cfg, store: store, settings: controlSettings{Backend: "memory", Services: cfg.Services, Revision: 1, Additional: map[string]agentDefinition{"other": {Name: "Other"}}}, log: testLogger()}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"version": "4", "alerts": []map[string]any{{"status": "firing", "startsAt": time.Now().UTC(), "labels": map[string]string{"service": "checkout", "alertname": "HighLag"}}}}
	send := func(id, token string, want int) {
		t.Helper()
		if w := request(h, "POST", "/v1/agents/"+id+"/webhook", token, data); w.Code != want {
			t.Fatalf("%s: %d %s", id, w.Code, w.Body)
		}
	}
	send("sre", "bad", 401)
	send("unknown", "webhook", 404)
	send("sre", "webhook", 202)
	backend := store.(state.RoutedBackend)
	claim := func(id string) (state.Incident, error) {
		return backend.ClaimFor(t.Context(), id, time.Now(), time.Minute)
	}
	if _, err := claim("other"); !errors.Is(err, state.ErrNotFound) {
		t.Fatal("other agent claimed targeted webhook")
	}
	send("other", "webhook", 202)
	one, err := claim("sre")
	if err != nil || one.AgentID != "sre" {
		t.Fatal(one, err)
	}
	two, err := claim("other")
	if err != nil || two.AgentID != "other" || one.ID == two.ID {
		t.Fatal(two, err)
	}
	config := func(ws bool) {
		t.Helper()
		w := request(h, "POST", "/v1/dashboard", "admin", controlAction{Action: "set_ingress", Revision: c.settings.Revision, AgentID: "sre", Ingress: &ingressOptions{WebSocket: ws}})
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	config(true)
	send("sre", "webhook", 403)
	server := httptest.NewServer(h)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/agents/sre/stream", http.Header{"Authorization": {"Bearer webhook"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	frame := func(event any, want int) string {
		t.Helper()
		if err := conn.WriteJSON(event); err != nil {
			t.Fatal(err)
		}
		var reply eventReceipt
		if err := conn.ReadJSON(&reply); err != nil || reply.Status != want {
			t.Fatal(reply, err)
		}
		return reply.ID
	}
	frame(map[string]string{}, 400)
	e := gatewayEvent{ID: "evt-1", Service: "checkout", Name: "Lag", Message: "queue full"}
	first := frame(e, 202)
	if first != frame(e, 202) {
		t.Fatal("replay was not deduplicated")
	}
	e.ID = "evt-2"
	frame(e, 202)
	if _, err := claim("other"); !errors.Is(err, state.ErrNotFound) {
		t.Fatal("stream event leaked")
	}
	stream, err := claim("sre")
	if err != nil || stream.Message != "queue full" {
		t.Fatal(stream, err)
	}
	config(false)
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("connection remained open")
	}
}
