package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func step(id string) Node {
	return Node{ID: id, Name: id, Role: "检查", Agent: "sre", Inputs: Signature{{"text", String}}, Outputs: Signature{{"text", String}}}
}
func chain() Definition {
	return Definition{Name: "复核", Nodes: []Node{step("a"), step("b")}, Edges: []Edge{{From: InputNode, Output: "text", To: "a", Input: "text"}, {From: "a", Output: "text", To: "b", Input: "text"}}}
}

func TestInvalidContracts(t *testing.T) {
	for name, modify := range map[string]func(*Definition){
		"无界环": func(d *Definition) { d.Edges[0].From = "b" },
		"错型":  func(d *Definition) { d.Nodes[0].Outputs[0].Type = Boolean },
		"悬空":  func(d *Definition) { d.Edges[1].To = "missing" },
		"缺输入": func(d *Definition) { d.Edges = d.Edges[:1] },
		"多来源": func(d *Definition) {
			d.Edges = append(d.Edges, Edge{From: InputNode, Output: "text", To: "b", Input: "text"})
		},
		"复检签名": func(d *Definition) { d.Nodes[1].Loop = &Loop{Until: "text", MaxRounds: 3} },
		"双目标":  func(d *Definition) { d.Nodes[0].Peer = "remote" },
	} {
		t.Run(name, func(t *testing.T) {
			d := chain()
			modify(&d)
			if _, err := Compile(d); err == nil {
				t.Fatal("expected invalid graph")
			}
		})
	}
	for _, raw := range []string{`{}`, `{"text":null}`, `{"text":true}`, `{"text":"a","text":"b"}`, `{"text":"x","extra":1}`, `{"text":"x"}{}`} {
		if _, err := (Signature{{"text", String}}).decode([]byte(raw)); err == nil {
			t.Fatal(raw)
		}
	}
	if _, err := (Signature{{"values", Strings}}).decode([]byte(`{"values":["a", null]}`)); err == nil {
		t.Fatal("null array element")
	}
}
func TestParallelJoinAndBoundedFeedback(t *testing.T) {
	d := chain()
	join := step("join")
	join.Inputs = Signature{{"first", String}, {"other", String}}
	join.Outputs = Signature{{"ok", Boolean}}
	join.Loop = &Loop{Until: "ok", MaxRounds: 2}
	d.Nodes = append(d.Nodes, join)
	d.Edges = []Edge{{From: InputNode, Output: "text", To: "a", Input: "text"}, {From: InputNode, Output: "text", To: "b", Input: "text"}, {From: "a", Output: "text", To: "join", Input: "first"}, {From: "b", Output: "text", To: "join", Input: "other"}}
	plan, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ready := make(chan struct{})
	var arrivals atomic.Int32
	results, err := plan.Run(ctx, "event", 2, func(ctx context.Context, n Node, in Invocation) ([]byte, error) {
		if n.ID == "join" {
			if len(in.Inputs) != 2 || string(in.Inputs["first"]) != `"a"` || string(in.Inputs["other"]) != `"b"` {
				return nil, errors.New("invalid join")
			}
			if in.Round == 2 && string(in.Previous["ok"]) != "false" {
				return nil, errors.New("missing local feedback")
			}
			return fmt.Appendf(nil, `{"ok":%t}`, in.Round == 2), nil
		}
		if len(in.Inputs) != 1 || string(in.Inputs["text"]) != `"event"` || in.Previous != nil {
			return nil, errors.New("unmapped state leaked")
		}
		if arrivals.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ready:
		}
		return fmt.Appendf(nil, `{"text":%q}`, n.ID), nil
	})
	if err != nil || results["join"].Rounds != 2 {
		t.Fatal(results, err)
	}
}
func TestLoopFailureStopsSuccessors(t *testing.T) {
	d := chain()
	d.Nodes[0].Outputs = append(d.Nodes[0].Outputs, Field{"done", Boolean})
	d.Nodes[0].Loop = &Loop{Until: "done", MaxRounds: 3}
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	_, err = p.Run(t.Context(), "x", 1, func(_ context.Context, n Node, _ Invocation) ([]byte, error) {
		calls++
		if n.ID != "a" {
			t.Error("unexpected successor")
		}
		return []byte(`{"text":"check","done":false}`), nil
	})
	if err == nil || calls != 3 {
		t.Fatal(calls, err)
	}
}
func TestFailureCancelsAndJoinsSibling(t *testing.T) {
	d := chain()
	d.Edges[1].From = InputNode
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	out, err := p.Run(ctx, "x", 2, func(ctx context.Context, n Node, _ Invocation) ([]byte, error) {
		if n.ID == "a" {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-started:
				return nil, errors.New("故障")
			}
		}
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	})
	if err == nil || ctx.Err() != nil || out["a"].Status != "failed" || out["a"].Error != "故障" || out["b"].Status != "interrupted" || string(out["b"].Inputs["text"]) != `"x"` {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("scheduler leaked a worker")
	}
}
