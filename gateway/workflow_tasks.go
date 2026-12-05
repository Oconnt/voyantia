package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"voyantia/orchestration/workflow"
	"voyantia/state"
)

type activeWorkflowTask struct {
	flowID string
	cancel context.CancelCauseFunc
}

var errTaskCancelled = errors.New("任务已由用户取消")

func (c *control) createWorkflowTask(w http.ResponseWriter, r *http.Request) {
	run := c.prepareWorkflow(w, r)
	if run == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tasksClosing || c.ctx.Err() != nil || c.taskStore == nil {
		writeError(w, 503, "后台任务服务不可用")
		return
	}
	if c.settings.Revision != run.revision {
		writeError(w, 409, "配置已更新，请重新打开工作流")
		return
	}
	if !c.acquireWorkflow(w) {
		return
	}
	now := time.Now()
	deadline := now.Add(executionTimeout(run.definition))
	def, err := json.Marshal(run.definition)
	task := state.WorkflowTask{
		WorkflowTaskSummary: state.WorkflowTaskSummary{ID: rand.Text(), FlowID: run.id, Status: "running", Created: now.UnixMilli()},
		Definition:          def, Inputs: run.inputs, Revision: run.revision,
	}
	if err == nil {
		err = c.taskStore.CreateWorkflowTask(r.Context(), task, deadline)
	}
	if err != nil {
		<-c.workflowRuns
		c.taskStoreError(w, err)
		return
	}
	ctx, stop := context.WithDeadline(c.ctx, deadline)
	ctx, cancel := context.WithCancelCause(ctx)
	c.activeTasks[task.ID] = activeWorkflowTask{run.id, cancel}
	c.taskWorkers.Go(func() {
		defer func() {
			cancel(nil)
			stop()
			<-c.workflowRuns
		}()
		c.executeTask(ctx, cancel, run, task.ID)
	})
	w.Header().Set("Location", r.URL.Path+"/"+task.ID)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": task.ID})
}

func (c *control) executeTask(ctx context.Context, cancel context.CancelCauseFunc, run *workflowExecution, id string) {
	var progressErr error
	results, err := c.executeWorkflow(ctx, run, id, func(result workflow.Result) {
		if progressErr != nil || ctx.Err() != nil {
			return
		}
		raw, err := json.Marshal(result)
		if err == nil {
			err = c.taskStore.RecordWorkflowNode(ctx, id, result.Node, raw)
		}
		if err != nil && ctx.Err() == nil {
			progressErr = err
			cancel(err)
		}
	})
	// Once execution returns, a late cancel must not acknowledge a change to a finalized run.
	c.mu.Lock()
	delete(c.activeTasks, id)
	c.mu.Unlock()
	status, reason := "completed", ""
	switch {
	case progressErr != nil:
		status, reason = "failed", "无法保存节点进度"
		c.log.Error("workflow task progress write failed", "task_id", id, "error", progressErr)
	case errors.Is(context.Cause(ctx), errTaskCancelled):
		status, reason = "cancelled", errTaskCancelled.Error()
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status, reason = "failed", "工作流执行超时"
	case ctx.Err() != nil:
		status, reason = "failed", "执行服务已停止"
	case err != nil:
		status, reason = "failed", err.Error()
	}
	if results == nil {
		results = map[string]workflow.Result{}
	}
	for _, n := range run.definition.Nodes {
		if _, ok := results[n.ID]; !ok {
			results[n.ID] = workflow.Result{Node: n.ID, Status: "not_run"}
		}
	}
	// Commit remaining partial outputs even when the execution context has ended.
	finalCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	raw, err := json.Marshal(results)
	if err == nil {
		err = c.taskStore.FinishWorkflowTask(finalCtx, id, status, reason, raw, time.Now())
	}
	if err != nil {
		c.log.Error("workflow task finalization failed", "task_id", id, "error", err)
	}
}

func (c *control) taskStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, state.ErrNotFound) {
		writeError(w, 404, "任务不存在")
		return
	}
	c.log.Error("workflow task storage failed", "error", err)
	writeError(w, 503, "任务记录暂时不可用")
}

func (c *control) taskHistoryReady(w http.ResponseWriter, r *http.Request) bool {
	c.mu.Lock()
	_, exists := c.settings.Workflows[r.PathValue("id")]
	c.mu.Unlock()
	if !exists {
		writeError(w, 404, "工作流不存在")
		return false
	}
	if c.taskStore == nil {
		writeError(w, 503, "后台任务服务不可用")
		return false
	}
	// Allow time for a timed-out worker to commit its last progress.
	if err := c.taskStore.ExpireWorkflowTasks(r.Context(), time.Now().Add(-5*time.Second)); err != nil {
		c.taskStoreError(w, err)
		return false
	}
	return true
}

func (c *control) listWorkflowTasks(w http.ResponseWriter, r *http.Request) {
	if !c.taskHistoryReady(w, r) {
		return
	}
	query := r.URL.Query()
	filter := query.Get("status")
	if filter != "" && filter != "running" && filter != "finished" {
		writeError(w, 400, "任务状态无效")
		return
	}
	var before int64
	if cursor := query.Get("before"); cursor != "" {
		var err error
		before, err = strconv.ParseInt(cursor, 10, 64)
		if err != nil || before <= 0 {
			writeError(w, 400, "分页游标无效")
			return
		}
	}
	const pageSize = 40
	rows, err := c.taskStore.ListWorkflowTasks(r.Context(), r.PathValue("id"), filter, before, pageSize+1)
	if err != nil {
		c.taskStoreError(w, err)
		return
	}
	var next int64
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		next = rows[len(rows)-1].Sequence
	}
	writeJSON(w, 200, struct {
		Items []state.WorkflowTaskSummary `json:"items"`
		Next  int64                       `json:"next,omitempty"`
	}{rows, next})
}

func (c *control) getWorkflowTask(w http.ResponseWriter, r *http.Request) {
	if !c.taskHistoryReady(w, r) {
		return
	}
	task, err := c.taskStore.GetWorkflowTask(r.Context(), r.PathValue("id"), r.PathValue("task"))
	if err != nil {
		c.taskStoreError(w, err)
		return
	}
	restoreWorkflowTaskInputs(&task)
	writeJSON(w, 200, task)
}

// Older task records have outputs but no bound inputs. Enrich the response from
// its immutable snapshot without changing history or invoking an Agent.
func restoreWorkflowTaskInputs(task *state.WorkflowTask) {
	var results map[string]workflow.Result
	if json.Unmarshal(task.Results, &results) != nil {
		return
	}
	for _, r := range results {
		if r.Inputs != nil || r.Status == "skipped" || r.Status == "not_run" {
			continue
		}
		var def workflow.Definition
		if json.Unmarshal(task.Definition, &def) != nil {
			return
		}
		plan, err := workflow.Compile(def)
		if err == nil && plan.RestoreResultInputs(task.Inputs, results) {
			if raw, err := json.Marshal(results); err == nil {
				task.Results = raw
			}
		}
		return
	}
}

func (c *control) cancelWorkflowTask(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	task, ok := c.activeTasks[r.PathValue("task")]
	if !ok || task.flowID != r.PathValue("id") {
		writeError(w, 409, "任务已结束或未在此服务上运行")
		return
	}
	task.cancel(errTaskCancelled)
	writeJSON(w, 202, map[string]string{"status": "cancelling"})
}
