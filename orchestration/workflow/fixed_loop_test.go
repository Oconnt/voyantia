package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func debateDefinition() Definition {
	text := Signature{{"text", String}}
	transcript := Signature{{"transcript", Array}}
	return Definition{Version: 2, Name: "辩论赛", Nodes: []Node{
		{Type: Start, ID: InputNode, Name: "开场", Position: &Position{}, Outputs: text},
		{Type: Feedback, ID: "debate", Name: "辩论", Position: &Position{}, Inputs: text, Outputs: transcript,
			Loop: &Loop{Mode: "fixed", MaxRounds: 10, Members: []LoopMember{
				{Name: "正", Agent: "a", Role: "正方角色"}, {Name: "反", Peer: "b", Role: "反方角色"},
			}}},
		{Type: Agent, ID: "judge", Name: "裁判", Agent: "c", Role: "裁判角色", Position: &Position{}, Inputs: transcript, Outputs: text},
		{Type: End, ID: "end", Name: "结束", Position: &Position{}, Inputs: text},
	}, Edges: []Edge{
		{From: InputNode, Output: "text", To: "debate", Input: "text"},
		{From: "debate", Output: "transcript", To: "judge", Input: "transcript"},
		{From: "judge", Output: "text", To: "end", Input: "text"},
	}}
}

func TestFixedRoundBarrierAndJudgment(t *testing.T) {
	d := debateDefinition()
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	var expected []RoundRecord
	var entered [10]atomic.Int32
	var gates [10]chan struct{}
	for i := range gates {
		gates[i] = make(chan struct{})
		expected = append(expected, RoundRecord{i + 1, []Statement{{"正", fmt.Sprint("正", i+1)}, {"反", fmt.Sprint("反", i+1)}}})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	judgments := 0
	nextUpdate := 1
	results, err := p.RunObserved(ctx, []byte(`{"text":"开场"}`), 2, func(ctx context.Context, n Node, in Invocation) ([]byte, error) {
		if n.ID == "judge" {
			var transcript []RoundRecord
			if json.Unmarshal(in.Inputs["transcript"], &transcript) != nil || !reflect.DeepEqual(transcript, expected) {
				return nil, errors.New("裁判未收到完整、有序的记录")
			}
			judgments++
			return []byte(`{"text":"判决"}`), nil
		}
		i := in.Round - 1
		if string(in.Inputs["text"]) != `"开场"` || i < 0 || i >= len(gates) || len(in.History) != i ||
			(i > 0 && !reflect.DeepEqual(in.History, expected[:i])) {
			return nil, fmt.Errorf("成员 %s 收到错误的第 %d 轮上下文", n.Name, in.Round)
		}
		if entered[i].Add(1) == 2 {
			close(gates[i])
		}
		select {
		case <-gates[i]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return json.Marshal(map[string]string{"text": fmt.Sprint(n.Name, in.Round)})
	}, func(r Result) {
		if r.Node != "debate" || r.Status != "running" || r.Rounds == 0 {
			return
		}
		if r.Rounds != nextUpdate || len(r.History) != nextUpdate-1 {
			t.Errorf("unexpected round progress %d, history length %d", r.Rounds, len(r.History))
		}
		nextUpdate++
	})
	if err != nil || nextUpdate != 11 || judgments != 1 || string(results["end"].Output["text"]) != `"判决"` {
		t.Fatal(err, results)
	}
	for i := range entered {
		if entered[i].Load() != 2 {
			t.Fatalf("round %d did not have two calls", i+1)
		}
	}
}

func TestFixedLoopMemberFailureStopsBeforeJudge(t *testing.T) {
	p, err := Compile(debateDefinition())
	if err != nil {
		t.Fatal(err)
	}
	results, err := p.Run(t.Context(), "开场", 1, func(_ context.Context, n Node, in Invocation) ([]byte, error) {
		if n.ID == "judge" || in.Round > 2 {
			t.Error("unexpected downstream call", n.Name, in.Round)
		}
		if n.Name == "反" && in.Round == 2 {
			return []byte(`{"text":" "}`), nil
		}
		return []byte(`{"text":"发言"}`), nil
	})
	r := results["debate"]
	if err == nil || !strings.Contains(err.Error(), "第 2 轮「反」") || r.Status != "failed" || r.Output != nil || len(r.History) != 1 {
		t.Fatal(err, r)
	}
}

func TestFixedLoopValidation(t *testing.T) {
	for name, edit := range map[string]func(*Node){
		"invalid rounds":        func(n *Node) { n.Loop.MaxRounds = 21 },
		"no members":            func(n *Node) { n.Loop.Members = nil },
		"repeated name":         func(n *Node) { n.Loop.Members[1].Name = n.Loop.Members[0].Name },
		"ambiguous target":      func(n *Node) { n.Loop.Members[0].Peer = "remote" },
		"legacy condition":      func(n *Node) { n.Loop.Until = "verified" },
		"ambiguous executor":    func(n *Node) { n.Agent = "sre" },
		"no outputs":            func(n *Node) { n.Outputs = nil },
		"unknown output member": func(n *Node) { n.Loop.OutputMember = "unknown" },
		"unknown record field":  func(n *Node) { field := "missing"; n.Loop.RecordField = &field },
		"invalid record type": func(n *Node) {
			field := "score"
			n.Loop.RecordField = &field
			n.Outputs = append(n.Outputs, Field{"score", Number})
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := debateDefinition()
			edit(&d.Nodes[1])
			if _, err := Compile(d); err == nil {
				t.Fatal("accepted invalid loop")
			}
		})
	}
}

func TestFixedLoopCancellationAndSharedConcurrency(t *testing.T) {
	d := debateDefinition()
	// Two independent loops share the same invocation budget.
	second := d.Nodes[1]
	second.ID, second.Name = "another", "另一组"
	d.Nodes = append(d.Nodes, second)
	d.Edges = append(d.Edges, Edge{From: InputNode, Output: "text", To: second.ID, Input: "text"})
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var active atomic.Int32
	entered := make(chan struct{}, 4)
	done := make(chan error, 1)
	go func() {
		_, err := p.Run(ctx, "开场", 2, func(ctx context.Context, _ Node, _ Invocation) ([]byte, error) {
			count := active.Add(1)
			if count > 2 {
				t.Error("global concurrency exceeded", count)
			}
			entered <- struct{}{}
			defer active.Add(-1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		done <- err
	}()
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("members failed to run concurrently")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || active.Load() != 0 {
		t.Fatal("unfinished work after cancellation", err, active.Load())
	}
}

func TestFixedLoopOutputSignatures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		record    string
		outputs   Signature
		generated string
		wantError bool
	}{
		{"renamed record", "minutes", Signature{{"minutes", Array}}, "", false},
		{"plain text to end", "text", Signature{{"text", String}}, "", false},
		{"record and typed values", "minutes", Signature{{"minutes", Array}, {"winner", String}, {"score", Number}, {"approved", Boolean}, {"detail", Object}, {"items", Array}, {"tags", Strings}},
			`{"winner":"正","score":1,"approved":true,"detail":{"a":1},"items":[3],"tags":["a"]}`, false},
		{"generated only", "", Signature{{"transcript", Array}}, `{"transcript":[42]}`, false},
		{"invalid generated type", "", Signature{{"approved", Boolean}}, `{"approved":"yes"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := debateDefinition()
			loop := &d.Nodes[1]
			loop.Loop.MaxRounds = 2
			loop.Loop.RecordField = &tc.record
			loop.Loop.OutputMember = "反"
			loop.Outputs = tc.outputs
			end := d.Nodes[3]
			end.Inputs = tc.outputs
			d.Nodes = append(d.Nodes[:2], end)
			d.Edges = d.Edges[:1]
			for _, f := range tc.outputs {
				d.Edges = append(d.Edges, Edge{From: loop.ID, Output: f.Name, To: end.ID, Input: f.Name})
			}
			p, err := Compile(d)
			if err != nil {
				t.Fatal(err)
			}
			finalCalls := 0
			results, err := p.Run(t.Context(), "开场", 2, func(_ context.Context, n Node, in Invocation) ([]byte, error) {
				if n.Type == Agent {
					return json.Marshal(map[string]string{"text": fmt.Sprintf("%s%d", n.Name, in.Round)})
				}
				finalCalls++
				if n.Peer != "b" || len(in.History) != 2 || in.Round != 2 || string(in.Inputs["text"]) != `"开场"` || (tc.record != "" && n.Outputs.kind(tc.record) != "") {
					return nil, errors.New("incorrect output member, history or signature")
				}
				return []byte(tc.generated), nil
			})
			r := results[loop.ID]
			wantCalls := 0
			if tc.generated != "" {
				wantCalls = 1
			}
			if finalCalls != wantCalls {
				t.Fatalf("output member calls %d, want %d", finalCalls, wantCalls)
			}
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "approved") || r.Output != nil || len(r.History) != 2 || results[end.ID].Status == "completed" {
					t.Fatal(err, results)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(r.Output, results[end.ID].Output) || len(r.Output) != len(tc.outputs) {
				t.Fatal(err, results)
			}
			for _, f := range tc.outputs {
				if !f.Type.matches(r.Output[f.Name]) {
					t.Fatal("invalid typed output", f)
				}
			}
			switch loop.Outputs.kind(tc.record) {
			case Array:
				var rounds []RoundRecord
				if err := json.Unmarshal(r.Output[tc.record], &rounds); err != nil || len(rounds) != 2 || rounds[1].Statements[1].Text != "反2" {
					t.Fatal(rounds, err)
				}
			case String:
				var text string
				if err := json.Unmarshal(r.Output[tc.record], &text); err != nil || text != "第 1 轮 · 正\n正1\n\n第 1 轮 · 反\n反1\n\n第 2 轮 · 正\n正2\n\n第 2 轮 · 反\n反2" {
					t.Fatal(text, err)
				}
			default:
				if string(r.Output["transcript"]) != "[42]" || len(r.History) != 2 {
					t.Fatal("lost custom output or original records")
				}
			}
		})
	}
}
