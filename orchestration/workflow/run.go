package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
)

// History contains only completed rounds of the current fixed-round loop.
type Invocation struct {
	Inputs   Values        `json:"inputs"`
	Round    int           `json:"round"`
	Previous Values        `json:"previous,omitempty"`
	History  []RoundRecord `json:"history,omitempty"`
}
type Invoke func(context.Context, Node, Invocation) ([]byte, error)
type Result struct {
	Status              string        `json:"status"`
	Error               string        `json:"error,omitempty"`
	Node                string        `json:"node"`
	Rounds              int           `json:"rounds"`
	Inputs              Values        `json:"inputs,omitempty"`
	InputsReconstructed bool          `json:"inputs_reconstructed,omitempty"`
	Output              Values        `json:"output"`
	Attempts            []Values      `json:"attempts,omitempty"`
	History             []RoundRecord `json:"history,omitempty"`
}

// bindInputs runs on the scheduler goroutine after every predecessor has settled.
// A missing branch output skips the node. Each port's sources follow DSL edge order.
func (p *Plan) bindInputs(n Node, start Values, results map[string]Result) (Values, error) {
	parts := make(map[string][]json.RawMessage, len(n.Inputs))
	for _, edge := range p.incoming[n.ID] {
		source := start
		if edge.From != InputNode {
			source = results[edge.From].Output
		}
		raw, ok := source[edge.Output]
		if !ok {
			if n.Type == End {
				continue // A complementary branch output may supply this field.
			}
			return nil, nil
		}
		value, err := edge.Transform.apply(raw, n.Inputs.kind(edge.Input))
		if err != nil {
			return nil, fmt.Errorf("输入 %s：%w", edge.Input, err)
		}
		parts[edge.Input] = append(parts[edge.Input], value)
	}
	inputs := make(Values, len(n.Inputs))
	for _, field := range n.Inputs {
		if len(parts[field.Name]) == 0 {
			return nil, nil
		}
		value, err := mergeInput(field.Type, parts[field.Name])
		if err != nil {
			return nil, fmt.Errorf("输入 %s：%w", field.Name, err)
		}
		inputs[field.Name] = value
	}
	return inputs, nil
}

func mergeInput(kind Kind, parts []json.RawMessage) (json.RawMessage, error) {
	if len(parts) == 1 {
		return parts[0], nil
	}
	switch kind {
	case String:
		texts := make([]string, len(parts))
		for i, raw := range parts {
			if err := json.Unmarshal(raw, &texts[i]); err != nil {
				return nil, err
			}
		}
		return json.Marshal(strings.Join(texts, "\n\n"))
	case Array, Strings:
		items := []json.RawMessage{}
		for _, raw := range parts {
			var batch []json.RawMessage
			if err := json.Unmarshal(raw, &batch); err != nil {
				return nil, err
			}
			items = append(items, batch...)
		}
		return json.Marshal(items)
	}
	return nil, fmt.Errorf("%s 类型不能合并多个来源", kind)
}

func runNode(ctx context.Context, n Node, in Invocation, invoke Invoke) (Result, error) {
	result := Result{Node: n.ID, Status: "completed", Inputs: in.Inputs}
	switch n.Type {
	case End:
		result.Output = in.Inputs
		return result, nil
	case Branch:
		port := "no"
		if string(in.Inputs["condition"]) == "true" {
			port = "yes"
		}
		result.Output = Values{port: in.Inputs["value"]}
		return result, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		in.Round++
		result.Rounds = in.Round
		raw, err := invoke(ctx, n, in)
		if err != nil {
			return result, err
		}
		out, err := n.Outputs.decode(raw)
		if err != nil {
			return result, err
		}
		if n.Loop != nil {
			result.Attempts = append(result.Attempts, out)
		}
		if n.Loop == nil || string(out[n.Loop.Until]) == "true" {
			result.Output = out
			return result, nil
		}
		if in.Round >= n.Loop.MaxRounds {
			return result, errors.New("达到复检上限，结束条件仍为 false")
		}
		in.Previous = out
	}
}

// Run 在依赖满足时立即派发；调度协程独占汇合状态，返回前收回全部工作协程。
func (p *Plan) Run(ctx context.Context, text string, parallel int, invoke Invoke) (map[string]Result, error) {
	raw, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return nil, err
	}
	return p.RunInput(ctx, raw, parallel, invoke)
}

var ErrInput = errors.New("业务输入与开始节点签名不符")

// ValidateInput checks the start signature before admitting a background task.
func (p *Plan) ValidateInput(raw json.RawMessage) error {
	if _, err := p.start.decode(raw); err != nil {
		return fmt.Errorf("%w：%v", ErrInput, err)
	}
	return nil
}

// RestoreResultInputs uses the original port binding rules to read pre-input-snapshot tasks.
// Only nodes with evidence of execution can acquire reconstructed inputs.
func (p *Plan) RestoreResultInputs(raw json.RawMessage, results map[string]Result) bool {
	start, err := p.start.decode(raw)
	if err != nil {
		return false
	}
	changed := false
	for id, r := range results {
		if r.Inputs != nil || r.Status == "skipped" || r.Status == "not_run" {
			continue
		}
		values := start
		if id != InputNode {
			n, ok := p.nodes[id]
			if !ok {
				continue
			}
			values, err = p.bindInputs(n, start, results)
			if err != nil || values == nil {
				continue
			}
		}
		r.Inputs, r.InputsReconstructed = values, true
		results[id] = r
		changed = true
	}
	return changed
}

// RunInput 验证开始节点签名，未命中条件分支的依赖链记录为 skipped。
func (p *Plan) RunInput(ctx context.Context, raw json.RawMessage, parallel int, invoke Invoke) (map[string]Result, error) {
	return p.RunObserved(ctx, raw, parallel, invoke, nil)
}

// RunObserved publishes status changes serially from the scheduler goroutine.
func (p *Plan) RunObserved(ctx context.Context, raw json.RawMessage, parallel int, invoke Invoke, observe func(Result)) (map[string]Result, error) {
	input, err := p.start.decode(raw)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrInput, err)
	}
	if parallel < 1 || parallel > 32 || invoke == nil {
		return nil, errors.New("调度参数无效")
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup

	type completion struct {
		result Result
		err    error
	}
	done := make(chan completion, parallel)
	// Share the invocation budget between ordinary nodes and all loop members.
	slots := make(chan struct{}, parallel)
	call := func(callCtx context.Context, n Node, in Invocation) ([]byte, error) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-callCtx.Done():
			return nil, callCtx.Err()
		}
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		return invoke(callCtx, n, in)
	}
	updates := make(chan Result)
	var progress func(Result)
	if observe != nil {
		progress = func(r Result) {
			select {
			case updates <- r:
			case <-ctx.Done():
			}
		}
	}
	outputs := map[string]Result{}
	settle := func(finished completion) Result {
		r := finished.result
		if finished.err != nil {
			r.Status, r.Error = "failed", finished.err.Error()
			if ctx.Err() != nil && (errors.Is(finished.err, context.Canceled) || errors.Is(finished.err, context.DeadlineExceeded)) {
				r.Status, r.Error = "interrupted", ""
			}
		}
		outputs[r.Node] = r
		return r
	}
	// On fail-fast or cancellation, keep the inputs and actual outcomes of already
	// dispatched siblings. At most parallel completions can be outstanding.
	defer func() {
		cancel()
		workers.Wait()
		close(done)
		for finished := range done {
			settle(finished)
		}
	}()
	notify := func(result Result) {
		if observe != nil {
			observe(result)
		}
	}
	totalNodes := len(p.nodes)
	if p.explicitStart {
		totalNodes++
		outputs[InputNode] = Result{Node: InputNode, Inputs: input, Output: input, Status: "completed"}
		notify(outputs[InputNode])
	}

	pending := maps.Clone(p.dependencies)
	ready := append([]string(nil), p.roots...)
	active := 0
	for len(outputs) < totalNodes {
		for len(ready) > 0 && active < parallel {
			if err := ctx.Err(); err != nil {
				return outputs, err
			}
			id := ready[0]
			ready = ready[1:]
			inputs, err := p.bindInputs(p.nodes[id], input, outputs)
			if err != nil {
				outputs[id] = Result{Node: id, Status: "failed", Error: err.Error()}
				notify(outputs[id])
				return outputs, fmt.Errorf("节点 %s：%w", p.nodes[id].Name, err)
			}
			if inputs == nil {
				active++
				done <- completion{result: Result{Node: id, Status: "skipped"}}
				continue
			}
			active++
			notify(Result{Node: id, Status: "running", Inputs: inputs})
			workers.Go(func() {
				n := p.nodes[id]
				if n.FixedLoop() {
					r, err := runFixedLoop(ctx, n, inputs, call, progress)
					done <- completion{r, err}
					return
				}
				r, err := runNode(ctx, n, Invocation{Inputs: inputs}, call)
				done <- completion{r, err}
			})
		}
		select {
		case <-ctx.Done():
			return outputs, ctx.Err()
		case update := <-updates:
			notify(update)
		case finished := <-done:
			active--
			r := settle(finished)
			id := r.Node
			notify(r)
			if finished.err != nil {
				return outputs, fmt.Errorf("节点 %s：%w", p.nodes[id].Name, finished.err)
			}
			for _, to := range p.next[id] {
				pending[to]--
				if pending[to] == 0 {
					ready = append(ready, to)
				}
			}
		}
	}
	return outputs, ctx.Err()
}
