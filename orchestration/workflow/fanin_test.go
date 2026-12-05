package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func fanInDefinition() Definition {
	text := Signature{{Name: "text", Type: String}}
	d := Definition{Version: 2, Name: "并行研判", Nodes: []Node{
		{ID: InputNode, Name: "开始", Type: Start, Outputs: text},
		step("probe"), step("open"), step("sre"),
		{ID: "end", Name: "结束", Type: End, Inputs: text},
	}}
	for i := range d.Nodes {
		d.Nodes[i].Position = &Position{}
		if d.Nodes[i].Type == "" {
			d.Nodes[i].Type = Agent
		}
	}
	for _, pair := range [][2]string{{InputNode, "probe"}, {InputNode, "open"}, {"probe", "sre"}, {"open", "sre"}, {"sre", "end"}} {
		d.Edges = append(d.Edges, Edge{From: pair[0], Output: "text", To: pair[1], Input: "text"})
	}
	d.Edges[2].Transform = Trim
	return d
}

func TestAgentFanInWaitsAndMergesInWireOrder(t *testing.T) {
	plan, err := Compile(fanInDefinition())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	openDone := make(chan struct{})
	var joined atomic.Int32
	result, err := plan.RunObserved(ctx, json.RawMessage(`{"text":"告警"}`), 2, func(ctx context.Context, n Node, in Invocation) ([]byte, error) {
		switch n.ID {
		case "open":
			return []byte(`{"text":"监控结果"}`), nil
		case "probe":
			select {
			case <-openDone:
				return []byte(`{"text":"  日志结果  "}`), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "sre":
			joined.Add(1)
			return json.Marshal(in.Inputs)
		}
		return nil, errors.New("unexpected agent")
	}, func(r Result) {
		if r.Node == "open" && r.Status == "completed" {
			close(openDone)
		}
	})
	if err != nil || joined.Load() != 1 || string(result["end"].Output["text"]) != `"日志结果\n\n监控结果"` ||
		string(result["sre"].Inputs["text"]) != string(result["end"].Output["text"]) {
		t.Fatal(result, joined.Load(), err)
	}
}

func TestFanInCompilerGuards(t *testing.T) {
	d := fanInDefinition()
	d.Edges = append(d.Edges, d.Edges[2])
	d.Edges[len(d.Edges)-1].Transform = Identity
	if _, err := Compile(d); err == nil {
		t.Fatal("duplicate endpoints allowed with a different transform")
	}
	d = fanInDefinition()
	d.Nodes[3].Inputs = Signature{{"text", Number}}
	d.Edges[2].Transform = FromJSON
	d.Edges[3].Transform = FromJSON
	if _, err := Compile(d); err == nil {
		t.Fatal("ambiguous numeric aggregation")
	}
	d = fanInDefinition()
	d.Nodes[3].Type = Feedback
	d.Nodes[3].Loop = &Loop{Until: "ok", MaxRounds: 2}
	d.Nodes[3].Outputs = Signature{{"text", String}, {"ok", Boolean}}
	if _, err := Compile(d); err != nil {
		t.Fatal(err)
	}
}

func TestFanInTypedLists(t *testing.T) {
	for _, tc := range []struct {
		kind       Kind
		a, b, want string
	}{
		{Array, `[1,{"a":2}]`, `[[3],false]`, `[1,{"a":2},[3],false]`},
		{Strings, `["","a"]`, `["b"]`, `["","a","b"]`},
		{Array, `[]`, `[]`, `[]`},
	} {
		d := fanInDefinition()
		d.Nodes[3].Inputs = Signature{{"text", tc.kind}}
		d.Edges[2].Transform = FromJSON
		d.Edges[3].Transform = FromJSON
		p, err := Compile(d)
		if err != nil {
			t.Fatal(err)
		}
		quote := func(s string) json.RawMessage { raw, _ := json.Marshal(s); return raw }
		values, err := p.bindInputs(d.Nodes[3], nil, map[string]Result{"probe": {Output: Values{"text": quote(tc.a)}}, "open": {Output: Values{"text": quote(tc.b)}}})
		if err != nil || string(values["text"]) != tc.want {
			t.Fatal(values, err)
		}
	}
}

func TestFanInSkippedPath(t *testing.T) {
	d := fanInDefinition()
	d.Nodes[0].Outputs = append(slices.Clone(d.Nodes[0].Outputs), Field{"active", Boolean})
	d.Nodes[1] = Node{ID: "probe", Name: "分支", Position: &Position{}, Type: Branch, Inputs: Signature{{"condition", Boolean}, {"value", String}}, Outputs: Signature{{"yes", String}, {"no", String}}}
	d.Edges[0].Input = "value"
	d.Edges = append(d.Edges, Edge{From: InputNode, Output: "active", To: "probe", Input: "condition"})
	d.Edges[2].Output = "yes"
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	results, err := p.RunInput(t.Context(), json.RawMessage(`{"text":"event","active":false}`), 2, func(_ context.Context, n Node, _ Invocation) ([]byte, error) {
		if n.ID != "open" {
			return nil, errors.New("join ran without all required inputs")
		}
		return []byte(`{"text":"metrics"}`), nil
	})
	if err != nil || results["sre"].Status != "skipped" || results["end"].Status != "skipped" {
		t.Fatal(results, err)
	}
}

func TestRestoreHistoricalNodeInputs(t *testing.T) {
	plan, err := Compile(fanInDefinition())
	if err != nil {
		t.Fatal(err)
	}
	input := json.RawMessage(`{"text":"start"}`)
	results := map[string]Result{
		InputNode: {Status: "completed", Output: Values{"text": json.RawMessage(`"start"`)}},
		"probe":   {Status: "completed", Output: Values{"text": json.RawMessage(`"  probe  "`)}},
		"open":    {Status: "completed", Output: Values{"text": json.RawMessage(`"open"`)}},
		"sre":     {Status: "failed", Error: "model error"},
		"end":     {Status: "not_run"},
	}
	if !plan.RestoreResultInputs(input, results) || !results["sre"].InputsReconstructed ||
		string(results["sre"].Inputs["text"]) != `"probe\n\nopen"` || results["end"].Inputs != nil ||
		results["sre"].Error != "model error" || plan.RestoreResultInputs(input, results) {
		t.Fatal(results)
	}
}
