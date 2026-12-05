package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	anthropic "github.com/anthropics/anthropic-sdk-go"
	openai "github.com/openai/openai-go/v3"
	"net/url"
	"strings"
	"testing"

	"google.golang.org/genai"
	provider "voyantia/model"
	"voyantia/orchestration/workflow"
)

func TestWorkflowModelResponseEnvelopes(t *testing.T) {
	text := workflow.Signature{{Name: "text", Type: workflow.String}}
	decision := append(workflow.Signature(nil), text...)
	decision = append(decision, workflow.Field{Name: "approved", Type: workflow.Boolean})
	for _, tc := range []struct {
		fields      workflow.Signature
		reply, want string
	}{
		{text, "第一行\n第二行", `{"text":"第一行\n第二行"}`},
		{text, `{"wrong":true}`, `{"wrong":true}`},
		{text, `{"text":`, `{"text":`},
		{decision, "```json\n{\"text\":\"理由\",\"approved\":false}\n```", `{"text":"理由","approved":false}`},
		{decision, "自然语言", "自然语言"},
	} {
		got, err := workflowModelOutput(tc.fields, tc.reply)
		if err != nil || string(got) != tc.want {
			t.Errorf("%q => %q, %v", tc.reply, got, err)
		}
	}
	schema := workflowResponseSchema(decision)
	if schema == nil || len(schema.Required) != 2 || schema.Properties["approved"].Type != genai.TypeBoolean {
		t.Fatal(schema)
	}
	if s := workflowResponseSchema(workflow.Signature{{Name: "metadata", Type: workflow.Object}}); s != nil {
		b, _ := json.Marshal(s)
		t.Fatalf("open-ended object was narrowed: %s", b)
	}
}

func TestWorkflowCallFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{&openai.Error{StatusCode: 429, Message: "private-body"}, "HTTP 429"},
		{&anthropic.Error{StatusCode: 403}, "HTTP 403"},
		{&genai.APIError{Code: 503, Message: "private-body"}, "HTTP 503"},
		{&url.Error{Op: "POST", URL: "https://private-body", Err: context.DeadlineExceeded}, "超时"},
		{errNoModelText, "正文"},
		{provider.ErrCompletionTokenLimit, "MAX_TOKENS"},
		{errors.New("private-body"), "未取得可分类"},
	} {
		err := workflowCallFailure(fmt.Errorf("private-body: %w", tc.cause))
		if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-body") || !errors.Is(err, tc.cause) {
			t.Errorf("expected %s, got %s", tc.want, err)
		}
	}
}
