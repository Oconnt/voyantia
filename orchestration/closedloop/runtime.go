package closedloop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/agent/workflowagents/loopagent"
	"google.golang.org/adk/v2/agent/workflowagents/parallelagent"
	"google.golang.org/adk/v2/agent/workflowagents/sequentialagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
	"voyantia/orchestration"
	"voyantia/skills"
)

type taskRuntime struct {
	runtimeContext
	api     *workload
	tools   skills.TaskTools
	dir     string
	cp      Checkpoint
	mu      sync.Mutex
	waiting bool
}

func putFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func delay(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func RunWorkload(ctx context.Context) error {
	w, err := localWorkload()
	if err != nil {
		return err
	}
	return runRuntime(ctx, w, "/workspace", false)
}
func runRuntime(ctx context.Context, w *workload, dir string, embeddedTools bool) error {
	var err error
	r := &taskRuntime{api: w, dir: dir}
	startup, stop := context.WithTimeout(ctx, 4*time.Minute)
	defer stop()
	for {
		if err = w.call(startup, "context", nil, &r.runtimeContext); err == nil {
			break
		}
		if err = delay(startup, time.Second); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithDeadline(ctx, r.Task.Deadline)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "voyantia-runtime", Version: "1"}, nil)
	var transport mcp.Transport = &mcp.StreamableClientTransport{Endpoint: mcpURL}
	if embeddedTools {
		serverSide, clientSide := mcp.NewInMemoryTransports()
		session, err := skills.TaskToolServer(w.toolCall).Connect(ctx, serverSide, nil)
		if err != nil {
			return err
		}
		defer session.Close()
		transport = clientSide
	}
	for {
		r.tools.Session, err = client.Connect(startup, transport, nil)
		if err == nil {
			break
		}
		if err = delay(startup, time.Second); err != nil {
			return err
		}
	}
	defer r.tools.Session.Close()
	return r.run(ctx)
}
func stage(name string, fn func(context.Context) (bool, error)) (agent.Agent, error) {
	return agent.New(agent.Config{Name: name, Run: func(ctx agent.InvocationContext) iter.Seq2[*session.Event, error] {
		return func(yield func(*session.Event, error) bool) {
			done, err := fn(ctx)
			if err != nil {
				yield(nil, err)
				return
			}
			ev := session.NewEvent(ctx, ctx.InvocationID())
			ev.Author = name
			ev.Actions.Escalate = done
			yield(ev, nil)
		}
	}})
}
func (r *taskRuntime) run(ctx context.Context) error {
	for name, raw := range r.Snapshot.Skills {
		doc, err := skills.ParseDocument(raw)
		if err != nil || doc.Name != name {
			return errors.New("invalid frozen skill")
		}
		if err = putFile(filepath.Join(r.dir, "skills", name, "SKILL.md"), []byte(raw)); err != nil {
			return err
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(r.dir, "session.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY, generation INTEGER NOT NULL, event TEXT NOT NULL)"); err != nil {
		return err
	}
	if r.Task.Digest != "" {
		b, err := os.ReadFile(filepath.Join(r.dir, "checkpoint.json"))
		if err != nil || Digest(b) != r.Task.Digest {
			return errors.New("workspace checkpoint integrity failure")
		}
		if err = json.Unmarshal(b, &r.cp); err != nil {
			return err
		}
	}
	var branches []agent.Agent
	for _, name := range []string{"metrics", "logs", "deployment", "changes"} {
		a, err := stage(name, func(ctx context.Context) (bool, error) { return false, r.collect(ctx, name) })
		if err != nil {
			return err
		}
		branches = append(branches, a)
	}
	parallel, err := parallelagent.New(parallelagent.Config{AgentConfig: agent.Config{Name: "diagnosis", SubAgents: branches}})
	if err != nil {
		return err
	}
	remediation, err := stage("remediation", func(ctx context.Context) (bool, error) { return false, r.remediate(ctx) })
	if err != nil {
		return err
	}
	sample, err := stage("sample", r.sample)
	if err != nil {
		return err
	}
	verify, err := loopagent.New(loopagent.Config{AgentConfig: agent.Config{Name: "verification", SubAgents: []agent.Agent{sample}}, MaxIterations: uint(max(1, r.Snapshot.Rule.MaxRounds))})
	if err != nil {
		return err
	}
	reporter, err := stage("reporter", func(ctx context.Context) (bool, error) { return false, r.report(ctx) })
	if err != nil {
		return err
	}
	workflow, err := sequentialagent.New(sequentialagent.Config{AgentConfig: agent.Config{Name: "closed_loop", SubAgents: []agent.Agent{parallel, remediation, verify, reporter}}})
	if err != nil {
		return err
	}
	engine, err := runner.NewInMemory("voyantia", workflow)
	if err != nil {
		return err
	}
	for ev, err := range engine.Run(ctx, r.Task.Tenant, r.Task.ID, genai.NewContentFromText("执行当前任务阶段", genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			return err
		}
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, "INSERT INTO events(generation,event) VALUES (?,?)", r.Task.Generation, string(b)); err != nil {
			return err
		}
	}
	return ctx.Err()
}
func (r *taskRuntime) collect(ctx context.Context, name string) error {
	if r.Task.Digest != "" {
		return nil
	}
	var b json.RawMessage
	err := r.tools.Call(ctx, name, skills.TaskToolArgs{}, &b)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		switch name {
		case "metrics":
			err = json.Unmarshal(b, &r.cp.Evidence.Metrics)
			for _, m := range r.cp.Evidence.Metrics {
				if m.Rate == nil || m.Error == nil {
					r.cp.Evidence.Gaps = append(r.cp.Evidence.Gaps, "metrics."+m.Window)
				}
			}
		case "logs":
			err = json.Unmarshal(b, &r.cp.Evidence.Logs)
			if err == nil && r.cp.Evidence.Logs == "" {
				r.cp.Evidence.Gaps = append(r.cp.Evidence.Gaps, "logs")
			}
		case "deployment":
			err = json.Unmarshal(b, &r.cp.Evidence.Deployment)
		case "changes":
			err = json.Unmarshal(b, &r.cp.Evidence.Changes)
		}
	}
	if err != nil {
		r.cp.Evidence.Gaps = append(r.cp.Evidence.Gaps, name)
	}
	return ctx.Err()
}

// The model can propose the fixed playbook action. The tool callback records a plan;
// only a subsequent instance with a matching approval can invoke the executor.
type assessmentModel struct {
	runtime    *taskRuntime
	assessment string
}

func (m *assessmentModel) Name() string { return m.runtime.Snapshot.Model }
func (m *assessmentModel) GenerateContent(ctx context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if m.assessment != "" {
			yield(&model.LLMResponse{Content: genai.NewContentFromText(m.assessment, genai.RoleModel)}, nil)
			return
		}
		r := m.runtime
		b, err := json.Marshal(object{"event": r.Event, "evidence": r.cp.Evidence, "skills": r.Snapshot.Skills, "runbook": r.Snapshot.Runbook, "allowed_restore": r.Snapshot.Rule})
		if err != nil {
			yield(nil, err)
			return
		}
		prompt := "结合手册回答事件中的问题。输出 JSON，字段为 summary、impact、facts（每条含 text、evidence_ids）、hypotheses、actions、gaps 及布尔值 request_restore。后三个文本列表分别列出待验证解释、后续事项及证据缺口。facts 至少一条，只引用以下可用证据：event、metrics.baseline、metrics.current、deployment、logs、change:ID。证据不足时标明未知。提出恢复方案时须引用异常指标和部署状态。\n" + string(b)
		var raw string
		if err = r.api.call(ctx, "generate", object{"prompt": prompt}, &raw); err != nil {
			yield(nil, err)
			return
		}
		var result struct {
			orchestration.Report
			Restore bool `json:"request_restore"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &result); err != nil {
			yield(nil, errors.New("invalid diagnostic response"))
			return
		}
		if err := orchestration.ValidateEvidenceReport(result.Report, availableReferences(r.cp.Evidence)); err != nil {
			yield(nil, err)
			return
		}
		var refs []string
		for _, fact := range result.Facts {
			for _, id := range fact.EvidenceIDs {
				if !slices.Contains(refs, id) {
					refs = append(refs, id)
				}
			}
		}
		r.cp.References = refs
		r.cp.Diagnosis = &result.Report
		m.assessment = result.Summary
		content := genai.NewContentFromText(m.assessment, genai.RoleModel)
		if result.Restore && slices.Contains(refs, "deployment") && slices.Contains(refs, "metrics.current") && eligible(r.Event, r.Snapshot, r.cp.Evidence) {
			content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "request_restore", Args: map[string]any{}}}}}
		}
		yield(&model.LLMResponse{Content: content}, nil)
	}
}
func (r *taskRuntime) diagnose(ctx context.Context) error {
	m := &assessmentModel{runtime: r}
	proposed, err := (skills.Skill[struct{}, string]{Name: "request_restore", Description: "提交固定目标的处置审批", Run: func(context.Context, struct{}) (string, error) { return "", errors.New("approval gate required") }}).ToTool()
	if err != nil {
		return err
	}
	planner, err := llmagent.New(llmagent.Config{Name: "planner", Model: m, Tools: []tool.Tool{proposed}, BeforeToolCallbacks: []llmagent.BeforeToolCallback{func(_ agent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
		if t.Name() != "request_restore" || len(args) != 0 || !eligible(r.Event, r.Snapshot, r.cp.Evidence) {
			return nil, ErrConflict
		}
		r.cp.Plan = &Plan{Task: r.Task.ID, Generation: r.Task.Generation, Rule: r.Snapshot.Rule, Target: r.cp.Evidence.Deployment, Revision: r.Snapshot.Revision, Expires: minTime(r.Task.Deadline, time.Now().UTC().Add(time.Duration(r.Snapshot.Rule.ApprovalMinutes)*time.Minute))}
		return map[string]any{"status": "requires_approval"}, nil
	}}})
	if err != nil {
		return err
	}
	engine, err := runner.NewInMemory("assessment", planner)
	if err != nil {
		return err
	}
	for _, err := range engine.Run(ctx, r.Task.Tenant, r.Task.ID, genai.NewContentFromText("诊断", genai.RoleUser), agent.RunConfig{MaxLLMCalls: 2}) {
		if err != nil {
			return err
		}
	}
	r.cp.Assessment = m.assessment
	if r.cp.Assessment == "" {
		return errors.New("missing assessment")
	}
	return nil
}
func (r *taskRuntime) remediate(ctx context.Context) error {
	if r.Task.Phase == "verifying" {
		return nil
	}
	if r.Task.Phase == "executing" {
		a := r.Task.Approval
		if a == nil || a.Decision != "approved" || r.cp.Plan == nil {
			return ErrConflict
		}
		b, err := json.Marshal(a)
		if err != nil {
			return err
		}
		if err = putFile(filepath.Join(r.dir, "approval.json"), b); err != nil {
			return err
		}
		if err = r.tools.Call(ctx, "execute", skills.TaskToolArgs{Digest: r.Task.Digest}, nil); err != nil {
			return err
		}
		return r.api.call(ctx, "context", nil, &r.runtimeContext)
	}
	if err := r.api.call(ctx, "plan", nil, nil); err != nil {
		return err
	}
	r.cp.EventID = r.Task.ID
	slices.Sort(r.cp.Evidence.Gaps)
	if err := r.diagnose(ctx); err != nil {
		r.cp.Plan = nil
		r.cp.Assessment = "诊断模型未返回有效结果，请依据已采集的证据人工研判。"
		r.cp.Evidence.Gaps = append(r.cp.Evidence.Gaps, "model")
	}
	b, err := json.Marshal(r.cp)
	if err != nil {
		return err
	}
	if err = putFile(filepath.Join(r.dir, "checkpoint.json"), b); err != nil {
		return err
	}
	if err = r.api.call(ctx, "checkpoint", checkpointInput{r.cp, Digest(b)}, nil); err != nil {
		return err
	}
	r.waiting = r.cp.Plan != nil
	if r.waiting {
		return nil
	}
	return r.api.call(ctx, "context", nil, &r.runtimeContext)
}
func (r *taskRuntime) sample(ctx context.Context) (bool, error) {
	if r.waiting || r.Task.Phase != "verifying" {
		return true, nil
	}
	if n := len(r.Task.Verification); n > 0 {
		next := r.Task.Verification[n-1].At.Add(time.Duration(r.Snapshot.Rule.IntervalSeconds) * time.Second)
		if err := delay(ctx, time.Until(next)+100*time.Millisecond); err != nil {
			return false, err
		}
	}
	if err := r.tools.Call(ctx, "verify", skills.TaskToolArgs{}, nil); err != nil {
		return false, err
	}
	err := r.api.call(ctx, "context", nil, &r.runtimeContext)
	return r.Task.Phase != "verifying", err
}
func (r *taskRuntime) report(ctx context.Context) error {
	if r.waiting {
		return nil
	}
	if r.Task.Phase != "reporting" {
		return fmt.Errorf("unexpected reporter phase %s", r.Task.Phase)
	}
	var draft Report
	if err := r.api.call(ctx, "draft-report", nil, &draft); err != nil {
		return err
	}
	if err := putFile(filepath.Join(r.dir, "report.md"), []byte(draft.Markdown)); err != nil {
		return err
	}
	return r.api.call(ctx, "report", skills.TaskToolArgs{Digest: Digest([]byte(draft.Markdown))}, nil)
}
