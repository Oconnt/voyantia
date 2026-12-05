package orchestration

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
	"voyantia/orchestration/workflow"
)

// WorkflowNode 复用绑定 Agent 的模型与只读工具。节点有自己的系统指令，每轮新建会话。
func (a *SREAgent) WorkflowNode(n workflow.Node) (workflow.Invoke, error) {
	cfg := withRole(a.readOnlyConfig, "workflow_"+n.ID, n.Instruction())
	generation := *cfg.GenerateContentConfig
	generation.MaxOutputTokens = 4096
	if provider, ok := cfg.Model.(interface{ WorkflowThinkingLevel() genai.ThinkingLevel }); ok && generation.ThinkingConfig == nil {
		generation.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: provider.WorkflowThinkingLevel()}
	}
	// Tool-capable requests and open-ended object/array ports retain their
	// prompt contract. Some providers cannot combine these with strict schemas.
	if len(cfg.Tools) == 0 {
		if schema := workflowResponseSchema(n.Outputs); schema != nil {
			generation.ResponseMIMEType = "application/json"
			generation.ResponseSchema = schema
		}
	}
	cfg.GenerateContentConfig = &generation
	cfg.AfterModelCallbacks = append(slices.Clone(cfg.AfterModelCallbacks), checkWorkflowReply)
	cfg.OnToolErrorCallbacks = append(slices.Clone(cfg.OnToolErrorCallbacks), func(_ agent.Context, t tool.Tool, _ map[string]any, cause error) (map[string]any, error) {
		return nil, &workflowFailure{description: "工具「" + t.Name() + "」执行失败", cause: cause}
	})
	worker, err := NewAgent(cfg)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, _ workflow.Node, in workflow.Invocation) ([]byte, error) {
		data, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		reply, err := chatSession(ctx, worker, nil, string(data))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, workflowCallFailure(err)
		}
		return workflowModelOutput(n.Outputs, reply)
	}, nil
}

func workflowResponseSchema(fields workflow.Signature) *genai.Schema {
	obj := &genai.Schema{Type: genai.TypeObject, Properties: make(map[string]*genai.Schema, len(fields))}
	for _, f := range fields {
		var schema genai.Schema
		switch f.Type {
		case workflow.String:
			schema.Type = genai.TypeString
		case workflow.Boolean:
			schema.Type = genai.TypeBoolean
		case workflow.Number:
			schema.Type = genai.TypeNumber
		case workflow.Strings:
			schema.Type = genai.TypeArray
			schema.Items = &genai.Schema{Type: genai.TypeString}
		default:
			return nil
		}
		obj.Properties[f.Name] = &schema
		obj.Required = append(obj.Required, f.Name)
	}
	return obj
}

func workflowModelOutput(fields workflow.Signature, reply string) ([]byte, error) {
	body := strings.TrimSpace(reply)
	head, inner, multiline := strings.Cut(body, "\n")
	head = strings.ToLower(strings.TrimSpace(head))
	if multiline && (head == "```json" || head == "```") && strings.HasSuffix(inner, "\n```") {
		return []byte(strings.TrimSpace(strings.TrimSuffix(inner, "\n```"))), nil
	}
	// A single string has an unambiguous plain-text representation. Structured
	// replies still go through the scheduler's strict field and type checks.
	if len(fields) == 1 && fields[0].Type == workflow.String && body != "" &&
		!strings.HasPrefix(body, "{") && !strings.HasPrefix(body, "[") && !strings.HasPrefix(body, "```") &&
		!json.Valid([]byte(body)) {
		return json.Marshal(map[string]string{fields[0].Name: body})
	}
	return []byte(body), nil
}
