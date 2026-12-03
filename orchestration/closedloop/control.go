package closedloop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"voyantia/orchestration"
	"voyantia/skills"
	"voyantia/state"
)

var ErrConflict = errors.New("incompatible task state")

type Deployment struct {
	HasAnnotations bool   `json:"has_annotations"`
	UID            string `json:"uid"`
	Version        string `json:"resource_version"`
	Image          string `json:"image"`
	Index          int    `json:"container_index"`
	Ready          bool   `json:"ready"`
	ActionID       string `json:"action_id,omitempty"`
}
type Evidence struct {
	Metrics    []Reading      `json:"metrics"`
	Logs       string         `json:"logs,omitempty"`
	Deployment Deployment     `json:"deployment"`
	Changes    []state.Change `json:"changes"`
	Gaps       []string       `json:"gaps,omitempty"`
}
type Reading struct {
	At     time.Time `json:"at"`
	Window string    `json:"window"`
	P95    *float64  `json:"p95_seconds,omitempty"`
	Rate   *float64  `json:"request_rate"`
	Error  *float64  `json:"error_ratio"`
}
type Plan struct {
	Task       string     `json:"task"`
	Generation int        `json:"generation"`
	Rule       Rule       `json:"rule"`
	Target     Deployment `json:"target"`
	Revision   uint64     `json:"revision"`
	Expires    time.Time  `json:"expires"`
}
type Checkpoint struct {
	Diagnosis  *orchestration.Report `json:"diagnosis,omitempty"`
	EventID    string                `json:"event_id"`
	References []string              `json:"evidence_ids,omitempty"`
	Evidence   Evidence              `json:"evidence"`
	Assessment string                `json:"assessment"`
	Plan       *Plan                 `json:"plan,omitempty"`
}
type Control struct {
	allowed     atomic.Uint64
	rejected    atomic.Uint64
	unavailable atomic.Uint64
	Config      Config
	Store       state.TaskBackend
	Kube        *Kubernetes
	Log         *slog.Logger
	Running     func(string) bool
	Metrics     *skills.Prometheus
	Logs        *skills.Loki
	Generate    func(context.Context, Snapshot, string) (string, error)
}

func Digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func snapshot(t state.Task) (Snapshot, error) {
	var s Snapshot
	err := json.Unmarshal(t.Snapshot, &s)
	return s, err
}
func (c *Control) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		now := time.Now().UTC()
		tasks, err := c.Store.DueTasks(ctx, now, 32)
		if err != nil && ctx.Err() == nil {
			c.Log.Error("AX scheduling scan failed", "error", err)
		}
		for _, t := range tasks {
			step, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := c.reconcile(step, t, now)
			cancel()
			if err != nil && !errors.Is(err, state.ErrLeaseLost) && ctx.Err() == nil {
				_ = c.Store.PostponeTask(ctx, t, now.Add(5*time.Second))
				c.Log.Warn("AX reconciliation deferred", "task", t.ID, "phase", t.Phase, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (c *Control) reconcile(ctx context.Context, t state.Task, now time.Time) error {
	s, err := snapshot(t)
	if err != nil {
		return err
	}
	next := now.Add(3 * time.Second)
	if t.Tenant != c.Config.Tenant {
		return ErrConflict
	}
	if t.Phase != "closed" && t.Phase != "reporting" && !t.Deadline.After(now) {
		if t.Approval != nil && t.Approval.Decision == "" {
			t.Approval.Decision = "expired"
			t.Approval.DecidedAt = now
		}
		if t.Action == "in_flight" {
			t.Sandbox = "lost"
			return c.recoverAction(ctx, t, s, now)
		}
		t.Phase = "reporting"
		t.Outcome = "任务超时，需要人工接手"
		return c.Store.SaveTask(ctx, t, now, nil)
	}
	switch t.Phase {
	case "queued":
		if !c.Running(t.AgentID) {
			return c.Store.PostponeTask(ctx, t, now.Add(10*time.Second))
		}
		t.Phase = "provisioning"
		t.Sandbox = "starting"
		return c.Store.ReserveTask(ctx, t, now, c.Config.MaxPods)
	case "waiting_approval", "resuming":
		// Finish removal of the old generation even if a decision arrived before suspension.
		if t.Sandbox != "suspended" {
			gone, err := c.Kube.Remove(ctx, c.Config, t, false)
			if err != nil {
				return err
			}
			if !gone {
				break
			}
			t.PodUID = ""
			t.Sandbox = "suspended"
		}
		if t.Approval == nil {
			return errors.New("missing durable approval")
		}
		if t.Approval.Decision == "" && !now.Before(t.Approval.Expires) {
			t.Approval.Decision = "expired"
			t.Approval.DecidedAt = now
		}
		switch t.Approval.Decision {
		case "approved":
			if !t.Approval.Expires.After(now) {
				t.Phase = "reporting"
				t.Outcome = "授权过期，未开始执行"
				break
			}
			t.Generation++
			t.Sandbox = "resuming"
			t.Phase = "provisioning"
			return c.Store.ReserveTask(ctx, t, now, c.Config.MaxPods)
		case "denied", "expired":
			t.Phase = "reporting"
			t.Outcome = "未执行：" + t.Approval.Decision
		default:
			next = minTime(t.Approval.Expires, t.Deadline)
		}
	case "provisioning":
		r, err := c.Kube.Ensure(ctx, c.Config, t, s)
		if err != nil {
			return err
		}
		if r.exited() {
			t.Phase = "reporting"
			t.Outcome = "沙箱在就绪前退出，需要人工接手"
			break
		}
		if r.Status.Phase == "Running" && r.Metadata.Deleting == nil {
			t.PodUID = r.Metadata.UID
			t.Sandbox = "running"
			t.Phase = "diagnosing"
			if t.Approval != nil {
				t.Phase = "executing"
			}
		}
	case "diagnosing", "planning", "executing", "verifying":
		var r kubeResource
		path := "/api/v1/namespaces/" + c.Config.Namespace + "/pods/" + podName(t)
		err := c.Kube.request(ctx, "GET", path, nil, &r)
		if err != nil && !hasStatus(err, 404) {
			return err
		}
		if err != nil || r.Metadata.UID != t.PodUID || r.Metadata.Deleting != nil || r.exited() {
			// A lost write response is not permission to issue another write.
			if t.Action == "in_flight" || t.Action == "confirmed" {
				t.Sandbox = "lost"
				return c.recoverAction(ctx, t, s, now)
			}
			t.Phase = "reporting"
			t.Outcome = "执行实例丢失，需要人工接手"
			t.HoldWorkspace = t.Digest != ""
		} else {
			return c.Store.PostponeTask(ctx, t, next)
		} // the runtime owns the revision while healthy
	case "reporting":
		return c.close(ctx, t, s, now)
	case "closed":
		gone, err := c.Kube.Remove(ctx, c.Config, t, false)
		if err != nil {
			return err
		}
		if gone {
			if c.Config.RetainWorkspace || t.HoldWorkspace {
				t.Sandbox = "retained"
				return c.Store.SaveTask(ctx, t, time.Time{}, nil)
			}
			deliveries, err := c.Store.Deliveries(ctx, t.ID)
			if err != nil {
				return err
			}
			for _, d := range deliveries {
				if (d.Channel == "jira" || d.Channel == "confluence") && d.State != "delivered" {
					t.Sandbox = "awaiting_archive"
					return c.Store.SaveTask(ctx, t, now.Add(time.Minute), nil)
				}
			}
			if Digest(t.Report) != t.ReportDigest {
				return errors.New("archive checksum mismatch")
			}
			gone, err = c.Kube.Remove(ctx, c.Config, t, true)
			if err != nil {
				return err
			}
		}
		if gone {
			t.Sandbox = "terminated"
			return c.Store.SaveTask(ctx, t, time.Time{}, nil)
		}
	default:
		return fmt.Errorf("unknown AX phase %q", t.Phase)
	}
	return c.Store.SaveTask(ctx, t, next, nil)
}
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
func (c *Control) close(ctx context.Context, t state.Task, s Snapshot, now time.Time) error {
	report, err := buildReport(t)
	if err != nil {
		t.HoldWorkspace = true
		t.Outcome = "检查点校验失败，已保留工作区供人工核查"
		trusted := t
		trusted.Checkpoint = nil
		trusted.Digest = ""
		report, err = buildReport(trusted)
		if err != nil {
			return err
		}
	}
	b, err := json.Marshal(report)
	if err != nil {
		return err
	}
	t.Report = b
	t.ReportDigest = Digest(b)
	t.Phase = "closed"
	t.Sandbox = "terminating"
	return c.Store.SaveTask(ctx, t, now, s.Channels)
}
func eligible(e state.Event, s Snapshot, ev Evidence) bool {
	if e.EventType == "message" || e.Status != "firing" || s.Rule.RestoreImage == "" || ev.Deployment.UID == "" || ev.Deployment.Version == "" || ev.Deployment.Image == "" || ev.Deployment.Image == s.Rule.RestoreImage || len(ev.Metrics) == 0 {
		return false
	}
	m := ev.Metrics[len(ev.Metrics)-1]
	return m.Window == "current" && m.Error != nil && m.Rate != nil && *m.Error <= 1 && *m.Error > s.Rule.MaxError && *m.Rate >= s.Rule.MinRate
}
func (c *Control) checkpoint(ctx context.Context, t state.Task, s Snapshot, cp Checkpoint, now time.Time) error {
	if t.Phase != "planning" || cp.EventID != t.ID || strings.TrimSpace(cp.Assessment) == "" {
		return ErrConflict
	}
	job, err := c.Store.Get(ctx, t.ID)
	if err != nil {
		return err
	}
	observed, err := c.Store.Observations(ctx, t.ID, t.Generation)
	if err != nil {
		return err
	}
	var trusted Evidence
	targets := map[string]any{"deployment": &trusted.Deployment, "metrics": &trusted.Metrics, "logs": &trusted.Logs, "changes": &trusted.Changes}
	for kind, body := range observed {
		if dst := targets[kind]; dst != nil {
			if err := json.Unmarshal(body, dst); err != nil {
				return err
			}
		}
	}
	trusted.Gaps = cp.Evidence.Gaps
	expected, err := json.Marshal(trusted)
	if err != nil {
		return err
	}
	supplied, err := json.Marshal(cp.Evidence)
	if err != nil {
		return err
	}
	if !bytes.Equal(expected, supplied) {
		return ErrConflict
	}
	for _, ref := range cp.References {
		if !knownEvidence(ref, cp.Evidence) {
			return ErrConflict
		}
	}
	if cp.Diagnosis != nil {
		if err := orchestration.ValidateEvidenceReport(*cp.Diagnosis, availableReferences(cp.Evidence)); err != nil {
			return ErrConflict
		}
	}
	if cp.Plan != nil {
		if cp.Diagnosis == nil {
			return ErrConflict
		}
		if !slices.Contains(cp.References, "deployment") || !slices.Contains(cp.References, "metrics.current") || len(cp.Evidence.Metrics) == 0 || now.Sub(cp.Evidence.Metrics[len(cp.Evidence.Metrics)-1].At) > 5*time.Minute {
			return ErrConflict
		}
		p := cp.Plan
		if !eligible(job.Alert, s, cp.Evidence) || p.Task != t.ID || p.Generation != t.Generation || p.Target != cp.Evidence.Deployment || p.Rule != s.Rule || p.Revision != s.Revision || !p.Expires.After(now) || p.Expires.After(t.Deadline) || p.Expires.After(now.Add(time.Duration(s.Rule.ApprovalMinutes)*time.Minute)) {
			return ErrConflict
		}
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	t.Checkpoint = raw
	t.Digest = Digest(raw)
	t.Evidence, err = json.Marshal(cp.Evidence)
	if err != nil {
		return err
	}
	if cp.Plan == nil {
		t.Phase = "reporting"
		t.Outcome = "仅完成诊断"
		if cp.Diagnosis == nil {
			t.Outcome = "需要人工研判"
		}
		return c.Store.SaveTask(ctx, t, now.Add(30*time.Second), nil)
	}
	planBytes, _ := json.Marshal(cp.Plan)
	t.Approval = &state.Approval{ID: Digest(append([]byte(t.ID), planBytes...)), Digest: Digest(planBytes), Expires: cp.Plan.Expires}
	t.Phase = "waiting_approval"
	t.Sandbox = "suspending"
	return c.Store.SaveTask(ctx, t, now, []string{"approval"})
}
func (c *Control) Decide(ctx context.Context, id, approval, digest, actor, decision string, now time.Time) error {
	if !slices.Contains(c.Config.Approvers, actor) || (decision != "approved" && decision != "denied") {
		return ErrConflict
	}
	for range 3 {
		t, err := c.Store.Task(ctx, id)
		if err != nil {
			return err
		}
		a := t.Approval
		if t.Tenant != c.Config.Tenant || a == nil || a.ID != approval || a.Digest != digest {
			return ErrConflict
		}
		if a.Decision != "" {
			if a.Decision == decision && a.Actor == actor {
				return nil
			}
			return ErrConflict
		}
		if t.Phase != "waiting_approval" || !now.Before(a.Expires) || !now.Before(t.Deadline) {
			return ErrConflict
		}
		a.Decision = decision
		a.Actor = actor
		a.DecidedAt = now
		err = c.Store.SaveTask(ctx, t, now, nil)
		if !errors.Is(err, state.ErrLeaseLost) {
			return err
		}
	}
	return ErrConflict
}
func (c *Control) readDeployment(ctx context.Context, r Rule) (Deployment, error) {
	var d Deployment
	var result struct {
		Metadata struct {
			UID, ResourceVersion string
			Generation           int64
			Annotations          map[string]string
		}
		Spec struct {
			Replicas *int
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string }
				}
			}
		}
		Status struct {
			ObservedGeneration                                int64
			ReadyReplicas, UpdatedReplicas, AvailableReplicas int
		}
	}
	err := c.Kube.request(ctx, "GET", deploymentPath(r), nil, &result)
	if err != nil {
		return d, err
	}
	for i, container := range result.Spec.Template.Spec.Containers {
		if container.Name == r.Container {
			d = Deployment{HasAnnotations: result.Metadata.Annotations != nil, UID: result.Metadata.UID, Version: result.Metadata.ResourceVersion, Image: container.Image, Index: i, ActionID: result.Metadata.Annotations["voyantia.io/action"]}
			n := result.Spec.Replicas
			d.Ready = n != nil && *n > 0 && result.Status.ObservedGeneration >= result.Metadata.Generation && result.Status.ReadyReplicas == *n && result.Status.UpdatedReplicas == *n && result.Status.AvailableReplicas == *n
			return d, nil
		}
	}
	return d, errors.New("configured container not found")
}
func deploymentPath(r Rule) string {
	return "/apis/apps/v1/namespaces/" + r.Namespace + "/deployments/" + r.Deployment
}
func (c *Control) recoverAction(ctx context.Context, t state.Task, s Snapshot, now time.Time) error {
	d, err := c.readDeployment(ctx, s.Rule)
	if err != nil {
		if !now.Before(t.Deadline) {
			t.Action = "unknown"
			t.Phase = "reporting"
			t.Outcome = "任务超时，处置结果无法核实，需要人工接手"
			return c.Store.SaveTask(ctx, t, now, nil)
		}
		return err
	}
	var cp Checkpoint
	if json.Unmarshal(t.Checkpoint, &cp) != nil || cp.Plan == nil {
		return ErrConflict
	}
	t.ActionReceipt = &state.ActionReceipt{ID: t.Approval.ID, UID: d.UID, Version: d.Version, Image: d.Image, At: now}
	if d.UID != cp.Plan.Target.UID || d.ActionID != t.Approval.ID || d.Image != s.Rule.RestoreImage {
		t.Action = "unknown"
		t.Phase = "reporting"
		t.Outcome = "写入结果无法确认，已停止自动处置并转人工"
	} else {
		t.Action = "confirmed"
		t.Phase = "verifying"
		if t.Sandbox != "running" {
			t.Phase = "reporting"
			t.Outcome = "动作已确认，缺少复检结果"
		}
	}
	if t.Phase == "reporting" && t.Sandbox == "running" {
		now = now.Add(30 * time.Second)
	}
	return c.Store.SaveTask(ctx, t, now, nil)
}
func (c *Control) execute(ctx context.Context, t state.Task, s Snapshot, now time.Time) error {
	if t.Phase != "executing" || t.Approval == nil || t.Approval.Decision != "approved" || !t.Deadline.After(now) {
		return ErrConflict
	}
	if t.Action != "" {
		return ErrConflict
	}
	var cp Checkpoint
	if Digest(t.Checkpoint) != t.Digest || json.Unmarshal(t.Checkpoint, &cp) != nil || cp.Plan == nil {
		return ErrConflict
	}
	b, _ := json.Marshal(cp.Plan)
	if Digest(b) != t.Approval.Digest || cp.Plan.Rule != s.Rule || c.Config.Rules == nil || c.Config.Rules[s.Service] != s.Rule || !slices.Contains(c.Config.Approvers, t.Approval.Actor) || !t.Approval.Expires.After(now) {
		t.Phase = "reporting"
		t.Outcome = "授权或策略已失效，未执行处置"
		return c.Store.SaveTask(ctx, t, now.Add(30*time.Second), nil)
	}
	target, err := c.readDeployment(ctx, s.Rule)
	if err != nil {
		return err
	}
	if target.UID != cp.Plan.Target.UID || target.Version != cp.Plan.Target.Version || target.Image != cp.Plan.Target.Image {
		t.Phase = "reporting"
		t.Outcome = "资源已变化，请重新评估"
		return c.Store.SaveTask(ctx, t, now.Add(30*time.Second), nil)
	}
	t.Action = "in_flight"
	if err := c.Store.SaveTask(ctx, t, now, nil); err != nil {
		return err
	}
	t.Version++
	// JSON Patch tests fence the external resource even across an ambiguous HTTP response.
	idx := fmt.Sprintf("/spec/template/spec/containers/%d", target.Index)
	patch := []object{{"op": "test", "path": "/metadata/uid", "value": target.UID}, {"op": "test", "path": "/metadata/resourceVersion", "value": target.Version}, {"op": "test", "path": idx + "/name", "value": s.Rule.Container}, {"op": "test", "path": idx + "/image", "value": target.Image}, {"op": "replace", "path": idx + "/image", "value": s.Rule.RestoreImage}}
	if !target.HasAnnotations {
		patch = append(patch, object{"op": "add", "path": "/metadata/annotations", "value": object{}})
	}
	patch = append(patch, object{"op": "add", "path": "/metadata/annotations/voyantia.io~1action", "value": t.Approval.ID})
	if !time.Now().Before(t.Approval.Expires) || !time.Now().Before(t.Deadline) {
		return ErrConflict
	}
	writeCtx, cancel := context.WithDeadline(ctx, minTime(t.Deadline, t.Approval.Expires))
	defer cancel()
	// Both successful and ambiguous responses require a resource readback.
	_ = c.Kube.request(writeCtx, "PATCH", deploymentPath(s.Rule), patch, nil)
	return c.recoverAction(ctx, t, s, time.Now().UTC())
}
func (c *Control) metric(ctx context.Context, service, kind string, at time.Time) (*float64, error) {
	if c.Metrics == nil {
		return nil, errors.New("metrics source disabled")
	}
	m, err := c.Metrics.QueryAt(ctx, service, kind, at)
	if err != nil {
		return nil, err
	}
	if len(m.Samples) != 1 || len(m.Warnings) > 0 {
		return nil, errors.New("insufficient metric data")
	}
	if math.Abs(m.Samples[0].UnixSeconds-float64(at.Unix())) > 60 {
		return nil, errors.New("stale metric sample")
	}
	v, err := strconv.ParseFloat(m.Samples[0].Value, 64)
	if err != nil {
		return nil, err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return nil, errors.New("invalid metric")
	}
	return &v, nil
}

func knownEvidence(id string, e Evidence) bool {
	return availableReferences(e)[id]
}

func (c *Control) Cancel(ctx context.Context, id string, now time.Time) error {
	t, err := c.Store.Task(ctx, id)
	if err != nil {
		return err
	}
	if t.Tenant != c.Config.Tenant {
		return ErrConflict
	}
	if t.CancelledAt != nil {
		return nil
	}
	if t.Action != "" || t.Phase == "reporting" || t.Phase == "closed" {
		return ErrConflict
	}
	if t.Approval != nil && t.Approval.Decision == "" {
		t.Approval.Decision = "revoked"
		t.Approval.DecidedAt = now
	}
	t.CancelledAt = &now
	t.Phase = "reporting"
	t.Sandbox = "terminating"
	t.Outcome = "管理员已取消任务，未执行变更"
	return c.Store.SaveTask(ctx, t, now, nil)
}

func availableReferences(e Evidence) map[string]bool {
	ids := map[string]bool{"event": true, "deployment": e.Deployment.UID != "", "logs": e.Logs != ""}
	for _, m := range e.Metrics {
		ids["metrics."+m.Window] = m.Error != nil || m.Rate != nil || m.P95 != nil
	}
	for _, c := range e.Changes {
		ids["change:"+c.ID] = true
	}
	return ids
}
