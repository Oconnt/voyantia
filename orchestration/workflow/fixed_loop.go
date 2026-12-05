package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
)

// RoundRecord is committed only after all members return. Statements follow
// the configured member order, irrespective of the order of completion.
type RoundRecord struct {
	Round      int         `json:"round"`
	Statements []Statement `json:"statements"`
}

type Statement struct {
	Member string `json:"member"`
	Text   string `json:"text"`
}

func (n Node) FixedLoop() bool {
	return n.Type == Feedback && n.Loop != nil && n.Loop.Mode == "fixed"
}

func (n Node) validateFixedLoop(version int) error {
	if version != 2 || !n.FixedLoop() || n.Agent != "" || n.Peer != "" || n.Loop.Until != "" {
		return errors.New("固定轮数循环需要在参与成员中指定执行目标")
	}
	if n.Loop.MaxRounds < 1 || n.Loop.MaxRounds > 20 || len(n.Loop.Members) < 1 || len(n.Loop.Members) > 4 {
		return errors.New("固定轮数循环支持 1 至 20 轮、1 至 4 个参与成员")
	}
	if !n.Inputs.valid() || !n.Outputs.valid() || len(n.Role) > 4096 {
		return errors.New("固定轮数循环的输入、输出各需 1 至 8 个有效字段，共同任务最多 4096 字节")
	}
	if field := n.recordField(); field != "" && n.Outputs.kind(field) != Array && n.Outputs.kind(field) != String {
		return fmt.Errorf("完整记录字段「%s」须为 array 或 string 输出", field)
	}
	names := map[string]bool{}
	for _, m := range n.Loop.Members {
		name := strings.TrimSpace(m.Name)
		if name == "" || name != m.Name || utf8.RuneCountInString(name) > 80 || names[name] {
			return errors.New("参与成员需要唯一名称（最多 80 字）")
		}
		names[name] = true
		if (m.Agent == "") == (m.Peer == "") || strings.TrimSpace(m.Role) == "" || len(m.Role) > 4096 {
			return fmt.Errorf("请为成员「%s」选择一个执行目标并填写角色任务", name)
		}
	}
	if who := n.Loop.OutputMember; who != "" && !names[who] {
		return fmt.Errorf("输出整理成员「%s」不在当前循环中", who)
	}
	return nil
}

func (n Node) recordField() string {
	if n.Loop.RecordField != nil {
		return *n.Loop.RecordField
	}
	// Previously saved fixed loops exported their full history on this port.
	if kind := n.Outputs.kind("transcript"); kind == Array || kind == String {
		return "transcript"
	}
	return ""
}

// The loop itself runs the output step, after the last member barrier.
// Its members are separate Agent invocations even if they share its display name.
func (n Node) outputNode() (Node, bool) {
	var fields Signature
	record := n.recordField()
	for _, f := range n.Outputs {
		if f.Name != record {
			fields = append(fields, f)
		}
	}
	if len(fields) == 0 {
		return Node{}, false
	}
	for _, m := range n.Loop.Members {
		if n.Loop.OutputMember == "" || m.Name == n.Loop.OutputMember {
			role := fmt.Sprintf("你负责整理循环「%s」的最终输出。共同任务：%s。根据原始 inputs 和已完成的全部 history，按输出签名提取或汇总结论。保留记录中的角色与事实，不再开始新的轮次。", n.Name, n.Role)
			return Node{ID: n.ID, Type: Feedback, Name: n.Name, Agent: m.Agent, Peer: m.Peer, Role: role, Inputs: n.Inputs, Outputs: fields}, true
		}
	}
	return Node{}, false // Compile rejects an unknown member.
}

func (n Node) memberNode(m LoopMember) Node {
	role := fmt.Sprintf("%s\n你是「%s」。%s\n共 %d 轮，round 是当前轮次，history 是各成员已完成轮次的记录。text 仅输出自己在本轮的发言。", n.Role, m.Name, m.Role, n.Loop.MaxRounds)
	return Node{ID: n.ID, Name: m.Name, Type: Agent, Agent: m.Agent, Peer: m.Peer, Role: role, Inputs: n.Inputs, Outputs: Signature{{"text", String}}}
}

// AgentNodes includes the individual execution targets of a fixed-round loop.
func (d Definition) AgentNodes() []Node {
	var targets []Node
	for _, n := range d.Nodes {
		if n.FixedLoop() {
			for _, m := range n.Loop.Members {
				targets = append(targets, n.memberNode(m))
			}
			if output, ok := n.outputNode(); ok {
				targets = append(targets, output)
			}
		} else if n.UsesAgent() {
			targets = append(targets, n)
		}
	}
	return targets
}

func memberStatement(ctx context.Context, member Node, in Invocation, invoke Invoke) (Statement, error) {
	raw, err := invoke(ctx, member, in)
	if err != nil {
		return Statement{}, err
	}
	out, err := member.Outputs.decode(raw)
	if err != nil {
		return Statement{}, err
	}
	var text string
	if err := json.Unmarshal(out["text"], &text); err != nil {
		return Statement{}, err
	}
	if strings.TrimSpace(text) == "" {
		return Statement{}, errors.New("发言为空")
	}
	return Statement{Member: member.Name, Text: text}, nil
}

func runFixedLoop(ctx context.Context, n Node, inputs Values, invoke Invoke, progress func(Result)) (Result, error) {
	r := Result{Node: n.ID, Inputs: inputs, Status: "running"}
	var transcript json.RawMessage
	for round := 1; round <= n.Loop.MaxRounds; round++ {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		r.Rounds = round
		if progress != nil {
			progress(r)
		}
		in := Invocation{Inputs: inputs, Round: round, History: r.History}
		record := RoundRecord{Round: round, Statements: make([]Statement, len(n.Loop.Members))}
		group, roundCtx := errgroup.WithContext(ctx)
		for i, m := range n.Loop.Members {
			group.Go(func() error {
				statement, err := memberStatement(roundCtx, n.memberNode(m), in, invoke)
				if err != nil {
					return fmt.Errorf("第 %d 轮「%s」：%w", round, m.Name, err)
				}
				record.Statements[i] = statement
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return r, err
		}
		history := append(r.History, record)
		raw, err := json.Marshal(history)
		if err != nil || len(raw) > maxOutput {
			return r, errors.New("循环记录超过 32 KiB，请缩短每轮发言")
		}
		r.History, transcript = history, raw
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	out := Values{}
	if output, ok := n.outputNode(); ok {
		if progress != nil {
			progress(r)
		}
		in := Invocation{Inputs: inputs, Round: r.Rounds, History: r.History}
		raw, err := invoke(ctx, output, in)
		if err == nil {
			out, err = output.Outputs.decode(raw)
		}
		if err != nil {
			return r, fmt.Errorf("整理循环输出：%w", err)
		}
	}
	field := n.recordField()
	if field != "" {
		if n.Outputs.kind(field) == String {
			var lines []string
			for _, item := range r.History {
				for _, s := range item.Statements {
					lines = append(lines, fmt.Sprintf("第 %d 轮 · %s\n%s", item.Round, s.Member, s.Text))
				}
			}
			out[field], _ = json.Marshal(strings.Join(lines, "\n\n"))
		} else {
			out[field] = transcript
		}
	}
	if len(n.Outputs) > 1 {
		raw, err := json.Marshal(out)
		if err != nil || len(raw) > maxOutput {
			return r, errors.New("循环节点输出超过 32 KiB，请缩短发言或整理结果")
		}
	}
	if n.Outputs.kind(field) == Array {
		r.History = nil // The output port already contains the structured records.
	}
	r.Status, r.Output = "completed", out
	return r, nil
}
