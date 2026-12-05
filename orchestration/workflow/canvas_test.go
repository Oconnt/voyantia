package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func TestCanvasExampleExecution(t *testing.T) {
	raw, err := os.ReadFile("../../docs/workflow-v2.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var d Definition
	if err = json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, review := range []bool{false, true} {
		business := json.RawMessage(`{"service":"checkout"}`)
		input, _ := json.Marshal(struct {
			Review bool            `json:"review"`
			Event  json.RawMessage `json:"event"`
		}{review, business})
		calls := 0
		out, err := p.RunInput(t.Context(), input, 3, func(_ context.Context, n Node, in Invocation) ([]byte, error) {
			calls++
			if n.ID != "quality" || string(in.Inputs["event"]) != string(business) {
				return nil, errors.New("unexpected mapping")
			}
			return json.Marshal(map[string]any{"event": business, "verified": in.Round == 2})
		})
		if err != nil || len(out) != len(d.Nodes) {
			t.Fatal(out, err)
		}
		if review {
			if calls != 2 || out["direct"].Status != "skipped" || string(out["reviewed"].Output["result"]) != `"{\"service\":\"checkout\"}"` {
				t.Fatal(out, calls)
			}
		} else if calls != 0 || out["reviewed"].Status != "skipped" || out["direct"].Status != "completed" {
			t.Fatal(out, calls)
		}
	}
	if _, err = p.RunInput(t.Context(), json.RawMessage(`{"review":"false","event":[]}`), 1, nil); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
	d.Edges[3].Transform = Identity
	if _, err = Compile(d); err == nil {
		t.Fatal("cross-type mapping without conversion")
	}
}
func TestPortConversions(t *testing.T) {
	for _, tc := range []struct {
		src string
		dst Kind
		ok  bool
	}{
		{`"[1,true]"`, Array, true}, {`"{}"`, Object, true}, {`"[]"`, Object, false}, {`"null"`, Object, false}, {`"1 2"`, Number, false},
	} {
		_, err := FromJSON.apply(json.RawMessage(tc.src), tc.dst)
		if (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
	}
}
