package orchestration

import (
	_ "embed"

	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
)

//go:embed oncall.md
var onCallInstruction string

// DefaultOnCallConfig returns an editable template for a read-only on-call agent.
func DefaultOnCallConfig(llm model.LLM, tools ...tool.Tool) llmagent.Config {
	return llmagent.Config{
		Name: "aiops_oncall", Description: "值班排障、告警研判和事故报告", Model: llm,
		Instruction: onCallInstruction, Tools: tools,
	}
}
