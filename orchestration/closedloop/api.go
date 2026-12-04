package closedloop

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"voyantia/state"
)

type runtimeContext struct {
	Task     state.Task  `json:"task"`
	Event    state.Event `json:"event"`
	Snapshot Snapshot    `json:"snapshot"`
}
type checkpointInput struct {
	Checkpoint Checkpoint `json:"checkpoint"`
	Digest     string     `json:"digest"`
}

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func decode(w http.ResponseWriter, r *http.Request, out any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

// All operations are task scoped; clients never supply destinations, Kubernetes paths, or headers.
func (c *Control) RuntimeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	recorder := &runtimeResponse{ResponseWriter: w, code: http.StatusOK}
	w = recorder
	defer func() {
		switch {
		case recorder.code < 300:
			c.allowed.Add(1)
		case recorder.code < 500:
			c.rejected.Add(1)
		default:
			c.unavailable.Add(1)
		}
		c.Log.Info("AX workload request", "tenant", c.Config.Tenant, "task", r.PathValue("id"), "operation", r.PathValue("operation"), "generation", r.Header.Get("X-AX-Generation"), "status", recorder.code, "duration_ms", time.Since(started).Milliseconds())
	}()
	ctx := r.Context()
	id := r.PathValue("id")
	t, err := c.Store.Task(ctx, id)
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if err != nil || !ok || t.Tenant != c.Config.Tenant || r.Header.Get("X-AX-Generation") != strconv.Itoa(t.Generation) || t.Sandbox != "running" || t.InstanceID == "" || !c.Executor.Authenticate(ctx, t, token) {
		send(w, 403, "workload identity rejected")
		return
	}
	if !time.Now().Before(t.Deadline) {
		send(w, 409, "task expired")
		return
	}
	s, err := snapshot(t)
	if err != nil || !c.matchesSnapshot(s) {
		send(w, 503, "snapshot unavailable")
		return
	}
	job, err := c.Store.Get(ctx, id)
	if err != nil {
		send(w, 503, "event unavailable")
		return
	}
	op := r.PathValue("operation")
	now := time.Now().UTC()
	var result any = struct{}{}
	switch op {
	case "context":
		result = runtimeContext{t, job.Alert, s}
	case "metrics", "logs", "deployment", "changes":
		if t.Phase != "diagnosing" && t.Phase != "planning" && t.Phase != "verifying" {
			err = ErrConflict
			break
		}
		result, err = c.observe(ctx, op, job.Alert, s)
		if err == nil && t.Phase != "verifying" {
			var b []byte
			b, err = json.Marshal(result)
			if err == nil {
				result, err = c.Store.RecordObservation(ctx, t, op, b, now)
			}
		}
	case "generate":
		if t.Phase != "planning" && t.Phase != "reporting" {
			err = ErrConflict
			break
		}
		var in struct {
			Prompt string `json:"prompt"`
		}
		if decode(w, r, &in) != nil || in.Prompt == "" || len(in.Prompt) > 256<<10 {
			send(w, 400, "invalid model request")
			return
		}
		if c.Generate == nil || t.ModelCalls >= 2 {
			err = ErrConflict
			break
		}
		t.ModelCalls++
		err = c.Store.SaveTask(ctx, t, now.Add(3*time.Second), nil)
		if err == nil {
			modelCtx, cancel := context.WithTimeout(ctx, 70*time.Second)
			defer cancel()
			result, err = c.Generate(modelCtx, s, in.Prompt)
		}
	case "plan":
		if t.Phase == "planning" {
			break
		}
		if t.Phase != "diagnosing" {
			err = ErrConflict
			break
		}
		t.Phase = "planning"
		err = c.Store.SaveTask(ctx, t, now.Add(5*time.Second), nil)
	case "checkpoint":
		var in checkpointInput
		if decode(w, r, &in) != nil {
			send(w, 400, "invalid checkpoint")
			return
		}
		b, _ := json.Marshal(in.Checkpoint)
		if Digest(b) != in.Digest {
			send(w, 422, "checkpoint digest mismatch")
			return
		}
		err = c.checkpoint(ctx, t, s, in.Checkpoint, now)
	case "execute":
		var proof struct {
			Digest string `json:"digest"`
		}
		if decode(w, r, &proof) != nil || proof.Digest != t.Digest {
			send(w, 409, "workspace proof mismatch")
			return
		}
		err = c.execute(ctx, t, s, now)
	case "draft-report":
		if t.Phase != "reporting" {
			err = ErrConflict
			break
		}
		result, err = buildReport(t)
	case "report":
		if t.Phase != "reporting" {
			err = ErrConflict
			break
		}
		var proof struct {
			Digest string `json:"digest"`
		}
		report, reportErr := buildReport(t)
		if reportErr != nil || decode(w, r, &proof) != nil || proof.Digest != Digest([]byte(report.Markdown)) {
			err = ErrConflict
			break
		}
		err = c.close(ctx, t, s, now)
	case "verify":
		err = c.verify(ctx, t, s, job.Service, now)
	default:
		send(w, 404, "unknown operation")
		return
	}
	if err != nil {
		status := 503
		if errors.Is(err, ErrConflict) || errors.Is(err, state.ErrLeaseLost) {
			status = 409
		}
		c.Log.Warn("AX operation failed", "task", id, "operation", op, "status", status)
		send(w, status, "operation rejected or unavailable")
		return
	}
	send(w, 200, result)
}
func (c *Control) observe(ctx context.Context, op string, e state.Event, s Snapshot) (any, error) {
	switch op {
	case "metrics":
		var readings []Reading
		for _, window := range []struct {
			name string
			at   time.Time
		}{{"baseline", e.StartedAt.Add(-5 * time.Minute)}, {"current", time.Now().UTC()}} {
			rate, _ := c.metric(ctx, e.Service, "request_rate", window.at)
			ratio, _ := c.metric(ctx, e.Service, "error_ratio", window.at)
			p95, _ := c.metric(ctx, e.Service, "p95_latency_seconds", window.at)
			readings = append(readings, Reading{At: window.at, Window: window.name, Rate: rate, Error: ratio, P95: p95})
		}
		return readings, nil
	case "logs":
		if c.Logs == nil {
			return nil, errors.New("logs unavailable")
		}
		return c.Logs.ErrorCount(ctx, e.Service, time.Now().UTC())
	case "deployment":
		if s.Rule.Deployment == "" {
			return nil, errors.New("deployment not configured")
		}
		return c.target(s.Rule).Observe(ctx, s.Rule)
	default:
		return c.Store.RecentChanges(ctx, e.Service, e.StartedAt.Add(-time.Hour), time.Now().UTC())
	}
}
func (c *Control) verify(ctx context.Context, t state.Task, s Snapshot, service string, now time.Time) error {
	if t.Phase != "verifying" || t.Action != "confirmed" {
		return ErrConflict
	}
	r := s.Rule
	if n := len(t.Verification); n > 0 && now.Before(t.Verification[n-1].At.Add(time.Duration(r.IntervalSeconds)*time.Second)) {
		return ErrConflict
	}
	d, _ := c.target(r).Observe(ctx, r)
	var cp Checkpoint
	if json.Unmarshal(t.Checkpoint, &cp) != nil || cp.Plan == nil {
		return ErrConflict
	}
	rate, _ := c.metric(ctx, service, "request_rate", now)
	ratio, _ := c.metric(ctx, service, "error_ratio", now)
	ready := d.Ready && d.UID == cp.Plan.Target.UID && d.Image == r.RestoreImage && d.ActionID == t.Approval.ID
	pass := ready && rate != nil && ratio != nil && *rate >= r.MinRate && *ratio <= r.MaxError
	t.Verification = append(t.Verification, state.Observation{At: now, Rate: rate, ErrorRatio: ratio, TargetReady: ready, Pass: pass})
	n := 0
	for i := len(t.Verification) - 1; i >= 0 && t.Verification[i].Pass; i-- {
		n++
	}
	if n >= r.Windows {
		t.Phase = "reporting"
		t.Outcome = "已验证恢复"
	} else if len(t.Verification) >= r.MaxRounds {
		t.Phase = "reporting"
		t.Outcome = "未验证恢复，需要人工接手"
	}
	if t.Phase == "reporting" {
		now = now.Add(30 * time.Second)
	}
	return c.Store.SaveTask(ctx, t, now, nil)
}

type Decision struct {
	Tenant   string `json:"tenant"`
	Task     string `json:"task"`
	Approval string `json:"approval"`
	Digest   string `json:"digest"`
	Actor    string `json:"actor"`
	Decision string `json:"decision"`
}

// The IM adapter verifies the provider callback first. Its signed receipt binds every field including actor.
func (c *Control) ApprovalHTTP(w http.ResponseWriter, r *http.Request) {
	key := os.Getenv(c.Config.ApprovalKeyEnv)
	stamp := r.Header.Get("X-AX-Timestamp")
	sec, err := strconv.ParseInt(stamp, 10, 64)
	now := time.Now().UTC()
	body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 16384))
	sig, sigErr := hex.DecodeString(r.Header.Get("X-AX-Signature"))
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(mac, "%s.", stamp)
	mac.Write(body)
	if c.Config.Channels["approval"].Driver == "feishu" || len(key) < 32 || err != nil || readErr != nil || sigErr != nil || sec < now.Unix()-300 || sec > now.Unix()+30 || !hmac.Equal(mac.Sum(nil), sig) {
		send(w, 401, "invalid callback signature")
		return
	}
	var d Decision
	if json.Unmarshal(body, &d) != nil || d.Tenant != c.Config.Tenant {
		send(w, 400, "invalid decision")
		return
	}
	err = c.Decide(r.Context(), d.Task, d.Approval, d.Digest, d.Actor, d.Decision, now)
	if err != nil {
		send(w, 409, "decision expired, conflicting or not authorized")
		return
	}
	send(w, 200, map[string]string{"status": "recorded"})
}

type runtimeResponse struct {
	http.ResponseWriter
	code int
}

func (w *runtimeResponse) WriteHeader(code int) { w.code = code; w.ResponseWriter.WriteHeader(code) }
func (c *Control) WriteMetrics(ctx context.Context, w io.Writer) {
	fmt.Fprintf(w, "# TYPE voyantia_ax_egress_requests_total counter\nvoyantia_ax_egress_requests_total{result=%q} %d\nvoyantia_ax_egress_requests_total{result=%q} %d\nvoyantia_ax_egress_requests_total{result=%q} %d\n", "accepted", c.allowed.Load(), "rejected", c.rejected.Load(), "unavailable", c.unavailable.Load())
	phases, err := c.Store.PhaseDurations(ctx)
	if err != nil {
		return
	}
	for _, p := range phases {
		fmt.Fprintf(w, "voyantia_ax_phase_elapsed_seconds{phase=%q} %g\nvoyantia_ax_phase_completions{phase=%q} %d\n", p.Phase, p.Seconds, p.Phase, p.Count)
	}
}
