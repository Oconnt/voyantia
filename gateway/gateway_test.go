package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voyantia/orchestration"
	"voyantia/skills"
	"voyantia/state"
)

const testWebhook = "webhook"
const testOperator = "operator"
const testChange = "change"

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func openTestStore(t *testing.T, path string) *state.Store {
	t.Helper()
	store, err := state.OpenStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func request(h http.Handler, method, path, token string, value any) *httptest.ResponseRecorder {
	body, _ := json.Marshal(value)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestWebhookToPersistedReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "incident.sqlite")
	store := openTestStore(t, path)
	cfg := Config{
		Services: map[string]skills.Runbook{"checkout": {}}, Capacity: 1,
		WebhookToken: testWebhook, OperatorToken: testOperator, ChangeToken: testChange,
	}
	gateway := NewGateway(store, cfg, testLogger())
	now := time.Now().UTC().Add(-time.Minute)
	item := map[string]any{
		"status": "firing", "fingerprint": "abcd",
		"startsAt": now, "labels": map[string]string{"service": "checkout", "alertname": "HighErrorRate"},
		"annotations": map[string]string{"secret": "do-not-persist"},
	}
	event := map[string]any{"version": "4", "alerts": []any{item}}
	if w := request(gateway, "POST", "/v1/alertmanager", testOperator, event); w.Code != http.StatusUnauthorized {
		t.Fatalf("operator submitted an alert: %d", w.Code)
	}
	w := request(gateway, "POST", "/v1/alertmanager", testWebhook, event)
	if w.Code != http.StatusAccepted {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var accepted struct{ IDs []string }
	if err := json.Unmarshal(w.Body.Bytes(), &accepted); err != nil || len(accepted.IDs) != 1 {
		t.Fatalf("bad accepted response: %s", w.Body)
	}
	id := accepted.IDs[0]
	if w := request(gateway, "POST", "/v1/alertmanager", testWebhook, event); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), id) {
		t.Fatalf("duplicate delivery: %d %s", w.Code, w.Body)
	}
	item["fingerprint"] = "abcd2"
	if w := request(gateway, "POST", "/v1/alertmanager", testWebhook, event); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected backpressure at capacity: %d %s", w.Code, w.Body)
	}

	job, err := store.Claim(t.Context(), time.Now(), 2*time.Minute)
	if err != nil || job.ID != id || job.Attempts != 1 {
		t.Fatalf("job %v, error %v", job, err)
	}
	orchestration.Process(t.Context(), store, job, func(_ context.Context, alert state.Alert) (json.RawMessage, string, error) {
		if alert.Service != "checkout" {
			t.Fatalf("unexpected service: %s", alert.Service)
		}
		return json.RawMessage(`{"collected":true}`), `{"summary":"example"}`, nil
	}, testLogger())
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, path)
	gateway = NewGateway(store, cfg, testLogger())

	w = request(gateway, "GET", "/v1/incidents/"+id, testOperator, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"completed"`) ||
		!strings.Contains(w.Body.String(), `"report":{"summary":"example"}`) ||
		!strings.Contains(w.Body.String(), `"evidence":{"collected":true}`) ||
		strings.Contains(w.Body.String(), "do-not-persist") {
		t.Fatalf("bad persisted incident: %d %s", w.Code, w.Body)
	}

	if w := request(gateway, "POST", "/v1/alertmanager", testWebhook, event); w.Code != http.StatusAccepted {
		t.Fatalf("expected new alert after capacity frees: %d %s", w.Code, w.Body)
	}
	w = request(gateway, "GET", "/v1/incidents?limit=1", testOperator, nil)
	var page struct {
		Incidents []state.Incident
		Cursor    string `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Incidents) != 1 || page.Cursor == "" {
		t.Fatalf("first incident page: %s", w.Body)
	}
	w = request(gateway, "GET", "/v1/incidents?limit=1&cursor="+page.Cursor, testOperator, nil)
	var second struct{ Incidents []state.Incident }
	if err := json.Unmarshal(w.Body.Bytes(), &second); err != nil || len(second.Incidents) != 1 ||
		second.Incidents[0].ID == page.Incidents[0].ID {
		t.Fatalf("second incident page: %s", w.Body)
	}
}

func TestLeaseRecoveryAndFencing(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "incident.sqlite"))
	ctx := t.Context()
	now := time.Now().UTC()
	alert := state.Alert{ID: "id", Service: "checkout"}
	if err := store.Enqueue(ctx, []state.Alert{alert}, now, 1); err != nil {
		t.Fatal(err)
	}
	first, err := store.Claim(ctx, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Minute)
	second, err := store.Claim(ctx, later, time.Minute)
	if err != nil || second.Attempts != 2 {
		t.Fatalf("expected second lease: %v, %v", second, err)
	}
	if err := store.Finish(ctx, first, later, nil, `{}`, ""); !errors.Is(err, state.ErrLeaseLost) {
		t.Fatalf("expired worker could finish: %v", err)
	}
	if err := store.Finish(ctx, second, later, nil, "", "temporary"); err != nil {
		t.Fatal(err)
	}
	last, err := store.Claim(ctx, later.Add(time.Minute), time.Minute)
	if err != nil || last.Attempts != 3 {
		t.Fatalf("expected final attempt: %v, %v", last, err)
	}
	if err := store.Finish(ctx, last, later.Add(time.Minute), nil, "", "terminal"); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, alert.ID)
	if err != nil || got.State != "failed" || got.Failure != "terminal" {
		t.Fatalf("terminal job: %v, %v", got, err)
	}
	retryAt := later.Add(2 * time.Minute)
	if err := store.Retry(ctx, alert.ID, retryAt, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.Retry(ctx, alert.ID, retryAt, 1); !errors.Is(err, state.ErrNotRetryable) {
		t.Fatalf("duplicate retry unexpectedly succeeded: %v", err)
	}
	retried, err := store.Claim(ctx, retryAt, time.Minute)
	if err != nil || retried.Attempts != 4 || retried.AttemptLimit != 6 {
		t.Fatalf("new retry cycle: %v, %v", retried, err)
	}
	if err := store.Finish(ctx, last, retryAt, nil, `{}`, ""); !errors.Is(err, state.ErrLeaseLost) {
		t.Fatalf("previous retry cycle is not fenced: %v", err)
	}
}

func TestChangesAreIdempotentAndRedacted(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "incident.sqlite"))
	gateway := NewGateway(store, Config{Services: map[string]skills.Runbook{"checkout": {}}, ChangeToken: testChange}, testLogger())
	at := time.Now().UTC()
	change := state.Change{ID: "deploy-001", Service: "checkout", At: at, Summary: "deploy v2 token=abc123"}
	for range 2 {
		if w := request(gateway, "POST", "/v1/changes", testChange, change); w.Code != http.StatusAccepted {
			t.Fatalf("expected accepted change: %d %s", w.Code, w.Body)
		}
	}
	change.Summary = "deploy v3"
	if w := request(gateway, "POST", "/v1/changes", testChange, change); w.Code != http.StatusConflict {
		t.Fatalf("expected conflicting change: %d", w.Code)
	}
	changes, err := store.RecentChanges(t.Context(), "checkout", at.Add(-time.Minute), at.Add(time.Second))
	if err != nil || len(changes) != 1 || changes[0].Summary != "deploy v2 [REDACTED]" {
		t.Fatalf("unexpected changes: %v, %v", changes, err)
	}
}
