package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// chatTransport bridges differences in compatible providers' Chat Completions
// dialects. ADK owns message conversion, function calls, tool results and streaming.
type chatTransport struct {
	provider  string
	miniMaxM4 bool
	next      http.RoundTripper
}

func (t chatTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != "POST" || req.Body == nil {
		return t.next.RoundTrip(req)
	}
	defer req.Body.Close()
	var body map[string]json.RawMessage
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	if limit, ok := body["max_completion_tokens"]; ok && !t.miniMaxM4 {
		body["max_tokens"] = limit
		delete(body, "max_completion_tokens")
	}
	switch t.provider {
	case "deepseek", "kimi":
		body["thinking"] = json.RawMessage(`{"type":"disabled"}`)
	case "qwen":
		body["enable_thinking"] = json.RawMessage("false")
	case "minimax":
		body["reasoning_split"] = json.RawMessage("true")
	}
	// Some compatible APIs reject response_format=json_schema. Supply the same
	// schema in the prompt; the incident pipeline validates JSON and citations.
	if raw, ok := body["response_format"]; ok {
		var format struct {
			Type       string
			JSONSchema struct{ Schema json.RawMessage } `json:"json_schema"`
		}
		if err := json.Unmarshal(raw, &format); err != nil {
			return nil, err
		}
		if format.Type == "json_schema" {
			var messages []map[string]json.RawMessage
			if err := json.Unmarshal(body["messages"], &messages); err != nil {
				return nil, err
			}
			instruction := "Return only a JSON object matching this schema, without Markdown fences: " + string(format.JSONSchema.Schema)
			if len(messages) > 0 && string(messages[0]["role"]) == `"system"` {
				var current string
				if err := json.Unmarshal(messages[0]["content"], &current); err != nil {
					// ADK may encode text content as an array of typed parts.
					var parts []map[string]json.RawMessage
					if err := json.Unmarshal(messages[0]["content"], &parts); err != nil {
						return nil, fmt.Errorf("invalid system content: %w", err)
					}
					text, _ := json.Marshal(instruction)
					parts = append(parts, map[string]json.RawMessage{"type": json.RawMessage(`"text"`), "text": text})
					messages[0]["content"], _ = json.Marshal(parts)
				} else {
					messages[0]["content"], _ = json.Marshal(current + "\n" + instruction)
				}
			} else {
				text, _ := json.Marshal(instruction)
				messages = append([]map[string]json.RawMessage{{"role": json.RawMessage(`"system"`), "content": text}}, messages...)
			}
			body["messages"], _ = json.Marshal(messages)
			delete(body, "response_format")
		}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	outgoing := req.Clone(req.Context())
	outgoing.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }
	outgoing.Body, _ = outgoing.GetBody()
	outgoing.ContentLength = int64(len(encoded))
	resp, err := t.next.RoundTrip(outgoing)
	if err == nil && t.miniMaxM4 && resp.StatusCode == http.StatusOK && string(body["stream"]) != "true" {
		resp.Body = &miniMaxCompletionBody{ReadCloser: resp.Body}
	}
	return resp, err
}

// ErrCompletionTokenLimit identifies an exhausted budget even if no visible
// text survived. ADK otherwise discards finish_reason for empty completions.
var ErrCompletionTokenLimit = errors.New("generation reached the completion token limit")

type miniMaxCompletionBody struct {
	io.ReadCloser
	prefix   []byte
	tooLarge bool
}

// Keep the normal SDK reader and retry semantics. Report a terminal model
// error only after the HTTP request succeeded and the full JSON was received.
func (b *miniMaxCompletionBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	const maxDiagnosticSize = 256 << 10
	if !b.tooLarge {
		if len(b.prefix)+n > maxDiagnosticSize {
			b.prefix, b.tooLarge = nil, true
		} else {
			b.prefix = append(b.prefix, p[:n]...)
		}
	}
	if err == io.EOF && len(b.prefix) > 0 {
		var reply struct {
			Choices []struct {
				Finish  string `json:"finish_reason"`
				Message struct {
					Content string
					Refusal string
					Tools   []json.RawMessage `json:"tool_calls"`
				}
			}
		}
		decoded := json.Unmarshal(b.prefix, &reply)
		b.prefix = nil
		if decoded == nil && len(reply.Choices) != 0 {
			first := reply.Choices[0]
			if first.Finish == "length" && first.Message.Content == "" && first.Message.Refusal == "" && len(first.Message.Tools) == 0 {
				return n, ErrCompletionTokenLimit
			}
		}
	}
	return n, err
}
