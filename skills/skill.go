package skills

import (
	"context"
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// Skill exposes a typed Go operation to the model using an ADK function declaration.
type Skill[Input, Output any] struct {
	Name        string
	Description string
	Run         func(context.Context, Input) (Output, error)
}

func (s Skill[I, O]) ToTool() (tool.Tool, error) {
	if s.Run == nil || s.Name == "" || s.Description == "" {
		return nil, fmt.Errorf("skill requires name, description and handler")
	}
	return functiontool.New(functiontool.Config{Name: s.Name, Description: s.Description}, func(ctx agent.Context, in I) (O, error) { return s.Run(ctx, in) })
}
