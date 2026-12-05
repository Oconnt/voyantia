package orchestration

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/genai"
)

func GenerateReport(ctx context.Context, onCall agent.Agent, question string, maxCalls int) (string, error) {
	engine, err := runner.NewInMemory("voyantia", onCall)
	if err != nil {
		return "", err
	}

	return runText(ctx, engine, "incident", question, maxCalls)
}

var errNoModelText = errors.New("Agent 未返回文本报告")

func runText(ctx context.Context, engine *runner.Runner, sessionID, question string, maxCalls int) (string, error) {
	message := genai.NewContentFromText(question, genai.RoleUser)
	var report strings.Builder
	for event, err := range engine.Run(ctx, "operator", sessionID, message, agent.RunConfig{MaxLLMCalls: maxCalls}) {
		if err != nil {
			return "", fmt.Errorf("运行 Agent: %w", err)
		}
		if event.ErrorCode != "" {
			return "", fmt.Errorf("模型返回错误 %s: %s", event.ErrorCode, event.ErrorMessage)
		}
		if event.Content == nil || !event.IsFinalResponse() {
			continue
		}
		for _, part := range event.Content.Parts {
			if part != nil && !part.Thought {
				report.WriteString(part.Text)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(report.String()) == "" {
		return "", errNoModelText
	}
	return report.String(), nil
}
