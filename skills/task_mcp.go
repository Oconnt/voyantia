package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"net/http"
)

type TaskToolArgs struct {
	Digest string `json:"digest,omitempty"`
}
type toolOutput struct {
	JSON string `json:"json"`
}

// TaskToolHandler exposes the fixed task-scoped operations over a loopback MCP transport.
func TaskToolHandler(call func(context.Context, string, TaskToolArgs) (json.RawMessage, error)) http.Handler {
	s := TaskToolServer(call)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}
func TaskToolServer(call func(context.Context, string, TaskToolArgs) (json.RawMessage, error)) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "voyantia-task-tools", Version: "1"}, nil)
	for _, name := range []string{"metrics", "logs", "deployment", "changes", "execute", "verify"} {
		mcp.AddTool(s, &mcp.Tool{Name: name, Description: "Task-scoped " + name}, func(ctx context.Context, _ *mcp.CallToolRequest, args TaskToolArgs) (*mcp.CallToolResult, toolOutput, error) {
			raw, err := call(ctx, name, args)
			return nil, toolOutput{string(raw)}, err
		})
	}
	return s
}

type TaskTools struct{ Session *mcp.ClientSession }

func (t TaskTools) Call(ctx context.Context, name string, args TaskToolArgs, out any) error {
	r, err := t.Session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err
	}
	if r.IsError {
		return fmt.Errorf("%s unavailable", name)
	}
	if out == nil {
		return nil
	}
	b, err := json.Marshal(r.StructuredContent)
	if err != nil {
		return err
	}
	var payload toolOutput
	if err = json.Unmarshal(b, &payload); err != nil {
		return err
	}
	return json.Unmarshal([]byte(payload.JSON), out)
}
