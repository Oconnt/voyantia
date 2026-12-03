package orchestration

import (
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
)

// NewAgent builds an ADK agent from the caller’s configuration.
func NewAgent(cfg llmagent.Config) (agent.Agent, error) {
	names := make(map[string]bool, len(cfg.Tools))
	for _, t := range cfg.Tools {
		if t == nil {
			return nil, fmt.Errorf("nil agent tool")
		}
		if names[t.Name()] {
			return nil, fmt.Errorf("duplicate agent tool %q", t.Name())
		}
		names[t.Name()] = true
	}
	return llmagent.New(cfg)
}
