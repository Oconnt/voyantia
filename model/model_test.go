package model

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMiniMaxCompletionWithoutFinalText(t *testing.T) {
	for _, tc := range []struct {
		finish, content string
		want            error
	}{
		{"length", "", ErrCompletionTokenLimit},
		{"stop", "", openaimodel.ErrNoTextOrToolContent},
		{"stop", "answer", nil},
		{"length", "partial", nil},
	} {
		t.Run(tc.finish+"_"+tc.content, func(t *testing.T) {
			calls := 0
			transport := roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if _, ok := payload["reasoning_effort"]; ok {
					t.Error("effort set on ordinary model call")
				}
				wire := `{"choices":[{"index":0,"finish_reason":"` + tc.finish + `","message":{"role":"assistant","reasoning_content":"internal","content":"` + tc.content + `"}}]}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(wire)), Request: r}, nil
			})
			llm, err := newModel(t.Context(), Config{Provider: "minimax", Name: "MiniMax-M4", APIKey: "sample"}, transport)
			if err != nil {
				t.Fatal(err)
			}
			req := &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("test", genai.RoleUser)}}
			events := 0
			for resp, err := range llm.GenerateContent(t.Context(), req, false) {
				events++
				if !errors.Is(err, tc.want) {
					t.Fatalf("error %v, want %v", err, tc.want)
				}
				if err == nil && (len(resp.Content.Parts) != 1 || resp.Content.Parts[0].Text != tc.content) {
					t.Fatal("incorrect visible text")
				}
				if err == nil && tc.finish == "length" && resp.FinishReason != genai.FinishReasonMaxTokens {
					t.Fatal("lost finish reason")
				}
			}
			if events != 1 || calls != 1 {
				t.Fatalf("events %d, upstream calls %d", events, calls)
			}
		})
	}
}

func TestProviderReportProtocols(t *testing.T) {
	for provider := range endpoints {
		t.Run(provider, func(t *testing.T) {
			cfg := Config{Provider: provider, Name: "test-model", APIKey: "sample"}
			if provider == "openai-compatible" {
				cfg.BaseURL = "http://localhost/v1"
			}
			called := false
			transport := roundTrip(func(r *http.Request) (*http.Response, error) {
				called = true
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				path, wantKey, reply := "/v1/chat/completions", "Authorization", `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
				switch provider {
				case "gemini":
					path, wantKey, reply = ":generateContent", "X-Goog-Api-Key", `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
				case "claude":
					path, wantKey, reply = "/v1/messages", "X-Api-Key", `{"id":"msg_test","type":"message","role":"assistant","model":"test-model","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`
				case "openai", "grok":
					path, reply = "/v1/responses", `{"id":"resp_test","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`
				default:
					if payload["response_format"] != nil || payload["max_tokens"] != float64(128) {
						t.Errorf("unexpected compatibility request: %v", payload)
					}
					messages, _ := json.Marshal(payload["messages"])
					if !strings.Contains(string(messages), "summary") || !strings.Contains(string(messages), "report instructions") {
						t.Errorf("schema or instruction lost: %s", messages)
					}
				}
				if !strings.HasSuffix(r.URL.Path, path) || !strings.Contains(r.Header.Get(wantKey), "sample") {
					t.Fatalf("unexpected endpoint or authentication: %s", r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
			})
			llm, err := newModel(t.Context(), cfg, transport)
			if err != nil {
				t.Fatal(err)
			}
			req := &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("incident", genai.RoleUser)}, Config: &genai.GenerateContentConfig{
				SystemInstruction: genai.NewContentFromText("report instructions", genai.RoleUser), MaxOutputTokens: 128, ResponseMIMEType: "application/json",
				ResponseSchema: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{"summary": {Type: genai.TypeString}}, Required: []string{"summary"}},
			}}
			var got string
			for event, err := range llm.GenerateContent(t.Context(), req, false) {
				if err != nil {
					t.Fatal(err)
				}
				if event.Content != nil {
					for _, part := range event.Content.Parts {
						got += part.Text
					}
				}
			}
			if !called || got != "ok" {
				t.Fatalf("provider response = %q", got)
			}
		})
	}
}

func TestCompatibleToolRoundTrip(t *testing.T) {
	calls := 0
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		var body struct {
			Tools    []json.RawMessage `json:"tools"`
			Messages []struct {
				Role, Content json.RawMessage
				ToolCallID    string `json:"tool_call_id"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Tools) != 1 {
			t.Fatal("missing tool declaration")
		}
		reply := `{"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"health","arguments":"{}"}}]}}]}`
		if calls == 2 {
			last := body.Messages[len(body.Messages)-1]
			if string(last.Role) != `"tool"` || last.ToolCallID != "call_1" || !strings.Contains(string(last.Content), "healthy") {
				t.Fatalf("tool response lost: %+v", last)
			}
			reply = `{"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
	})
	llm, err := newModel(t.Context(), Config{Provider: "deepseek", Name: "test-model", APIKey: "sample"}, transport)
	if err != nil {
		t.Fatal(err)
	}
	req := &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("check health", genai.RoleUser)}, Config: &genai.GenerateContentConfig{
		Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "health", Description: "Check service health", Parameters: &genai.Schema{Type: genai.TypeObject}}}}},
	}}
	var call *genai.FunctionCall
	for event, err := range llm.GenerateContent(t.Context(), req, false) {
		if err != nil {
			t.Fatal(err)
		}
		req.Contents = append(req.Contents, event.Content)
		call = event.Content.Parts[0].FunctionCall
	}
	if call == nil || call.Name != "health" || call.ID != "call_1" {
		t.Fatalf("invalid call: %+v", call)
	}
	req.Contents = append(req.Contents, &genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: call.ID, Name: call.Name, Response: map[string]any{"status": "healthy"}}}}})
	for event, err := range llm.GenerateContent(t.Context(), req, false) {
		if err != nil {
			t.Fatal(err)
		}
		if event.Content.Parts[0].Text != "done" {
			t.Fatal("missing final text")
		}
	}
	if calls != 2 {
		t.Fatalf("unexpected number of calls: %d", calls)
	}
}

func TestMiniMaxMessagesEndpoint(t *testing.T) {
	for _, base := range []string{"https://api.minimaxi.com/anthropic", "https://api.minimaxi.com/anthropic/"} {
		t.Run(base, func(t *testing.T) {
			transport := roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != "POST" || r.URL.Path != "/anthropic/v1/messages" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("anthropic-version") == "" {
					t.Fatalf("unexpected MiniMax Messages request to %s", r.URL.Path)
				}
				reply := `{"id":"msg_test","type":"message","role":"assistant","model":"test-model","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
			})
			llm, err := newModel(t.Context(), Config{Provider: "minimax", Name: "test-model", BaseURL: base, APIKey: "test-key"}, transport)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for resp, err := range llm.GenerateContent(t.Context(), &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("Reply OK", genai.RoleUser)}}, false) {
				if err != nil {
					t.Fatal(err)
				}
				if resp.Content != nil {
					for _, p := range resp.Content.Parts {
						got += p.Text
					}
				}
			}
			if got != "OK" {
				t.Fatalf("unexpected reply %q", got)
			}
		})
	}
}
