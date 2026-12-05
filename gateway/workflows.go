package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"voyantia/orchestration/workflow"
)

const workflowTimeout = 3 * time.Minute
const maxWorkflowTimeout = 30 * time.Minute

func executionTimeout(def workflow.Definition) time.Duration {
	timeout := workflowTimeout
	for _, n := range def.Nodes {
		if n.FixedLoop() {
			timeout += time.Duration(n.Loop.MaxRounds-1) * 90 * time.Second
		}
	}
	return min(timeout, maxWorkflowTimeout)
}

var workflowID = regexp.MustCompile("^[A-Za-z0-9]{16,64}$")

type workflowSummary struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Nodes       int             `json:"nodes"`
	Edges       int             `json:"edges"`
	Running     bool            `json:"running"`
	Preview     workflowPreview `json:"preview"`
}

// The catalog needs the shape of the graph, without Agent prompts or field mappings.
type workflowPreview struct {
	Nodes []previewNode `json:"nodes"`
	Links [][2]int      `json:"links"`
}

type previewNode struct {
	Kind     workflow.NodeKind  `json:"kind"`
	Position *workflow.Position `json:"position,omitempty"`
}

func summarizeWorkflow(id string, def workflow.Definition, running bool) workflowSummary {
	var preview workflowPreview
	index := make(map[string]int, len(def.Nodes)+1)
	if def.Version != 2 {
		index[workflow.InputNode] = 0
		preview.Nodes = append(preview.Nodes, previewNode{Kind: workflow.Start})
	}
	for _, n := range def.Nodes {
		kind := n.Type
		if kind == "" {
			kind = workflow.Agent
			if n.Loop != nil {
				kind = workflow.Feedback
			}
		}
		index[n.ID] = len(preview.Nodes)
		preview.Nodes = append(preview.Nodes, previewNode{Kind: kind, Position: n.Position})
	}
	seen := make(map[[2]int]bool)
	for _, e := range def.Edges {
		from, sourceOK := index[e.From]
		to, targetOK := index[e.To]
		link := [2]int{from, to}
		if sourceOK && targetOK && !seen[link] {
			preview.Links = append(preview.Links, link)
			seen[link] = true
		}
	}
	return workflowSummary{ID: id, Name: def.Name, Description: def.Description,
		Nodes: len(def.Nodes), Edges: len(def.Edges), Running: running, Preview: preview}
}

type workflowView struct {
	Revision   uint64               `json:"revision"`
	Items      []workflowSummary    `json:"items,omitempty"`
	Definition *workflow.Definition `json:"definition,omitempty"`
	Agents     map[string]string    `json:"agents"`
	Peers      []string             `json:"peers"`
}

func (c *control) workflows(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	view := workflowView{Revision: c.settings.Revision, Peers: slices.Sorted(maps.Keys(c.cfg.A2APeers)), Agents: map[string]string{}}
	for id, def := range c.settings.Additional {
		view.Agents[id] = def.Name
	}
	if !c.settings.PrimaryDeleted {
		view.Agents[c.settings.primaryID()] = c.settings.primary().Name
	}
	if id := r.PathValue("id"); id != "" {
		def, ok := c.settings.Workflows[id]
		if !ok {
			writeError(w, 404, "工作流不存在")
			return
		}
		view.Definition = &def
	} else {
		running := make(map[string]bool, len(c.activeTasks))
		for _, task := range c.activeTasks {
			running[task.flowID] = true
		}
		for id, def := range c.settings.Workflows {
			view.Items = append(view.Items, summarizeWorkflow(id, def, running[id]))
		}
		slices.SortFunc(view.Items, func(a, b workflowSummary) int { return strings.Compare(a.Name, b.Name) })
	}
	writeJSON(w, 200, view)
}

type workflowChange struct {
	Revision   uint64               `json:"revision"`
	Definition *workflow.Definition `json:"definition,omitempty"`
}

func (c *control) changeWorkflow(w http.ResponseWriter, r *http.Request) {
	var req workflowChange
	if !readJSON(w, r, &req, true) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.settings
	if req.Revision != next.Revision {
		writeError(w, 409, "配置已更新，请重新打开工作流后重试")
		return
	}
	id := r.PathValue("id")
	next.Workflows = maps.Clone(next.Workflows)
	if id != "" {
		if _, ok := next.Workflows[id]; !ok {
			writeError(w, 404, "工作流不存在")
			return
		}
	} else {
		if len(next.Workflows) >= 128 {
			writeError(w, 409, "工作流已达到 128 个上限")
			return
		}
		id = rand.Text()
	}
	if r.Method == http.MethodDelete {
		for _, active := range c.activeTasks {
			if active.flowID == id {
				writeError(w, 409, "此工作流仍有运行中的任务")
				return
			}
		}
		delete(next.Workflows, id)
	} else {
		def := req.Definition
		if def == nil {
			writeError(w, 400, "缺少工作流定义")
			return
		}
		def.Name = strings.TrimSpace(def.Name)
		if _, err := workflow.Compile(*def); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		for _, n := range def.AgentNodes() {
			_, peerOK := c.cfg.A2APeers[n.Peer]
			if (n.Agent != "" && !next.hasAgent(n.Agent)) || (n.Peer != "" && !peerOK) {
				writeError(w, 400, "节点「"+n.Name+"」的执行目标不可用")
				return
			}
		}
		for other, d := range next.Workflows {
			if other != id && strings.EqualFold(def.Name, d.Name) {
				writeError(w, 409, "工作流名称已存在")
				return
			}
		}
		if next.Workflows == nil {
			next.Workflows = map[string]workflow.Definition{}
		}
		next.Workflows[id] = *def
	}
	if !c.persistSettings(w, next) {
		return
	}
	writeJSON(w, 200, struct {
		ID       string `json:"id"`
		Revision uint64 `json:"revision"`
	}{id, c.settings.Revision})
}

var errWorkflowTarget = errors.New("执行目标不可用")

type workflowTargetKey struct {
	node, member string
	kind         workflow.NodeKind
}

// Hold the lock only to snapshot targets. A v2 branch may skip an unavailable target.
func (c *control) workflowTargets(def workflow.Definition) (map[workflowTargetKey]workflow.Invoke, error) {
	targets := make(map[workflowTargetKey]workflow.Invoke)
	for _, n := range def.AgentNodes() {
		fn, err := c.workflowTarget(n)
		if err != nil {
			if def.Version != 2 {
				return nil, err
			}
			fn = func(context.Context, workflow.Node, workflow.Invocation) ([]byte, error) { return nil, err }
		}
		targets[workflowTargetKey{n.ID, n.Name, n.Type}] = fn
	}
	return targets, nil
}

func (c *control) workflowTarget(n workflow.Node) (workflow.Invoke, error) {
	if n.Peer != "" {
		peer, ok := c.cfg.A2APeers[n.Peer]
		if !ok {
			return nil, fmt.Errorf("%w：节点「%s」的 A2A 端点未登记", errWorkflowTarget, n.Name)
		}
		return func(ctx context.Context, _ workflow.Node, in workflow.Invocation) ([]byte, error) {
			return peer.Invoke(ctx, n, in)
		}, nil
	}
	if !c.settings.hasAgent(n.Agent) {
		return nil, fmt.Errorf("%w：绑定的 Agent 已删除或不存在", errWorkflowTarget)
	}
	// Manual runs use the same applied runtime as chat. Running only
	// controls the background incident workers.
	a := c.runtimeFor(n.Agent)
	if a == nil {
		d := c.settings.Additional[n.Agent]
		if n.Agent == c.settings.primaryID() {
			d = c.settings.primary()
		}
		return nil, fmt.Errorf("%w：请在 Agent「%s」的模型配置页启用模型", errWorkflowTarget, d.Name)
	}
	fn, err := a.WorkflowNode(n)
	if err != nil {
		return nil, fmt.Errorf("%w：无法初始化节点「%s」", errWorkflowTarget, n.Name)
	}
	return fn, nil
}

type workflowExecution struct {
	id         string
	revision   uint64
	definition workflow.Definition
	inputs     json.RawMessage
	plan       *workflow.Plan
	targets    map[workflowTargetKey]workflow.Invoke
}

func (c *control) prepareWorkflow(w http.ResponseWriter, r *http.Request) *workflowExecution {
	var req struct {
		Revision uint64          `json:"revision"`
		Text     string          `json:"text"`
		Inputs   json.RawMessage `json:"inputs"`
	}
	if !readJSON(w, r, &req, true) {
		return nil
	}
	if req.Inputs == nil && (strings.TrimSpace(req.Text) == "" || len(req.Text) > 16384) {
		writeError(w, 400, "请输入 1 至 16384 字节的业务文本")
		return nil
	}
	if req.Inputs == nil {
		req.Inputs, _ = json.Marshal(map[string]string{"text": req.Text})
	} else if req.Text != "" || len(req.Inputs) > 32768 {
		writeError(w, 400, "请使用一组不超过 32 KiB 的业务输入")
		return nil
	}
	c.mu.Lock()
	def, ok := c.settings.Workflows[r.PathValue("id")]
	if !ok {
		c.mu.Unlock()
		writeError(w, 404, "工作流不存在")
		return nil
	}
	if req.Revision != c.settings.Revision {
		c.mu.Unlock()
		writeError(w, 409, "配置已更新，请重新打开工作流")
		return nil
	}
	targets, err := c.workflowTargets(def)
	c.mu.Unlock()
	if err != nil {
		writeError(w, 409, err.Error())
		return nil
	}
	plan, err := workflow.Compile(def)
	if err != nil {
		writeError(w, 400, err.Error())
		return nil
	}
	if err := plan.ValidateInput(req.Inputs); err != nil {
		writeError(w, 400, err.Error())
		return nil
	}
	return &workflowExecution{r.PathValue("id"), req.Revision, def, req.Inputs, plan, targets}
}

func (c *control) acquireWorkflow(w http.ResponseWriter) bool {
	select {
	case c.workflowRuns <- struct{}{}:
		return true
	default:
		writeError(w, 429, "工作流执行并发已满，请稍后重试")
		return false
	}
}

func (c *control) executeWorkflow(ctx context.Context, run *workflowExecution, taskID string, observe func(workflow.Result)) (map[string]workflow.Result, error) {
	started := time.Now()
	results, err := run.plan.RunObserved(ctx, run.inputs, 4, func(ctx context.Context, n workflow.Node, in workflow.Invocation) ([]byte, error) {
		return run.targets[workflowTargetKey{n.ID, n.Name, n.Type}](ctx, n, in)
	}, observe)
	if err != nil {
		// Node errors from registered targets are normalized before they reach
		// this boundary. Never log the invocation, model reply or raw SDK error.
		for _, n := range run.definition.Nodes {
			if result := results[n.ID]; result.Status == "failed" {
				c.log.Warn("workflow node failed", "workflow_id", run.id, "task_id", taskID, "node_id", n.ID,
					"agent_id", n.Agent, "round", result.Rounds, "elapsed_ms", time.Since(started).Milliseconds(), "reason", result.Error)
			}
		}
	}
	return results, err
}

func (c *control) runWorkflow(w http.ResponseWriter, r *http.Request) {
	run := c.prepareWorkflow(w, r)
	if run == nil || !c.acquireWorkflow(w) {
		return
	}
	defer func() { <-c.workflowRuns }()
	timeout := executionTimeout(run.definition)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	var observe func(workflow.Result)
	streaming := false
	controller := http.NewResponseController(w)
	encoder := json.NewEncoder(w)
	if r.Header.Get("Accept") == "application/x-ndjson" {
		observe = func(result workflow.Result) {
			if !streaming {
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Accel-Buffering", "no")
				streaming = true
			}
			if err := encoder.Encode(map[string]any{"type": "node", "result": result}); err != nil || controller.Flush() != nil {
				cancel()
			}
		}
	}
	results, err := c.executeWorkflow(ctx, run, "", observe)
	if streaming {
		if err != nil {
			_ = encoder.Encode(map[string]any{"type": "error", "error": err.Error(), "results": results})
		} else {
			_ = encoder.Encode(map[string]any{"type": "done", "results": results})
		}
		return
	}
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, workflow.ErrInput) {
			status = http.StatusBadRequest
		}
		if errors.Is(err, errWorkflowTarget) {
			status = http.StatusConflict
		}
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		writeJSON(w, status, map[string]any{"error": err.Error(), "results": results})
		return
	}
	writeJSON(w, 200, struct {
		Results map[string]workflow.Result `json:"results"`
	}{results})
}
