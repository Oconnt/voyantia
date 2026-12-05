package workflow

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestA2ASendMessage(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/message:send" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test-only" || r.Header.Get("A2A-Version") != "1.0" || r.Header.Get("Content-Type") != "application/a2a+json" {
			t.Error("incorrect service binding")
		}
		var req struct {
			Message message `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Message.Role != "ROLE_USER" || req.Message.ID == "" || len(req.Message.Parts) != 2 {
			t.Error("incorrect A2A message")
			return
		}
		var in Invocation
		if json.Unmarshal(req.Message.Parts[1].Data, &in) != nil || string(in.Inputs["text"]) != `"signal"` {
			t.Error("missing input")
		}
		w.Header().Set("Content-Type", "application/a2a+json")
		_, _ = w.Write([]byte(`{"task":{"status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"parts":[{"data":{"text":"ok"}}]}]}}`))
	}))
	defer server.Close()
	peers, err := ParsePeers(`{"review":{"url":"`+server.URL+`/agent","token_env":"TOKEN"}}`, func(string) string { return "test-only" })
	if err != nil {
		t.Fatal(err)
	}
	raw, err := peers["review"].send(t.Context(), server.Client(), step("review"), Invocation{Inputs: Values{"text": json.RawMessage(`"signal"`)}, Round: 1})
	if err != nil || string(raw) != `{"text":"ok"}` {
		t.Fatal(string(raw), err)
	}
	raw, err = peerOutput([]byte(`{"message":{"role":"ROLE_AGENT","parts":[{"text":"{\"text\":\"ok\"}"}]}}`))
	if err != nil || string(raw) != `{"text":"ok"}` {
		t.Fatal(string(raw), err)
	}
	if _, err := peerOutput([]byte(`{"task":{"status":{"state":"TASK_STATE_INPUT_REQUIRED"}}}`)); err == nil {
		t.Fatal("accepted incomplete task")
	}
}
