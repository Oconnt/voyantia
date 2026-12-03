package gateway

import (
	"encoding/json"
	"net/http"
	"time"

	"voyantia/orchestration/closedloop"
	"voyantia/state"
)

// PagerDuty v3 Webhook Subscriptions can attach the gateway's Authorization header.
func (c *control) pagerDuty(w http.ResponseWriter, r *http.Request, raw json.RawMessage, target string) {
	var batch struct {
		Event struct {
			ID   string    `json:"id"`
			Kind string    `json:"event_type"`
			At   time.Time `json:"occurred_at"`
			Data struct {
				ID, Title string
				Created   time.Time `json:"created_at"`
				Service   struct{ ID, Summary string }
			}
		}
	}
	if err := json.Unmarshal(raw, &batch); err != nil {
		writeError(w, 400, "无效的 PagerDuty 事件")
		return
	}
	e := batch.Event
	if e.Kind == "" || e.ID == "" {
		writeError(w, 400, "无效的 PagerDuty 事件")
		return
	}
	if e.Kind != "incident.triggered" && e.Kind != "incident.resolved" {
		writeJSON(w, 202, map[string]int{"ignored": 1})
		return
	}
	now := time.Now().UTC()
	if !namePattern.MatchString(e.ID) || !namePattern.MatchString(e.Data.ID) || e.At.IsZero() || e.At.After(now.Add(5*time.Minute)) || len(e.Data.Title) > 4096 {
		writeError(w, 400, "无效的 PagerDuty 事故或时间")
		return
	}
	service := e.Data.Service.ID
	c.mu.Lock()
	if _, ok := c.settings.Services[service]; !ok {
		service = e.Data.Service.Summary
	}
	c.mu.Unlock()
	if !servicePattern.MatchString(service) {
		writeError(w, 400, "PagerDuty 服务未登记")
		return
	}
	started := e.Data.Created
	if started.IsZero() {
		started = e.At
	}
	if started.After(e.At) {
		writeError(w, 400, "无效的 PagerDuty 事故时间")
		return
	}
	job := state.Event{Source: "pagerduty", EventType: "alert", EventID: e.ID, AgentID: target, Service: service, Name: "PagerDutyIncident", Status: "firing", Message: redact(e.Data.Title), StartedAt: started.UTC(), ID: closedloop.Digest([]byte("pagerduty\x00" + target + "\x00" + e.ID)), CorrelationID: closedloop.Digest([]byte("pagerduty\x00" + target + "\x00" + e.Data.ID))}
	if e.Kind == "incident.resolved" {
		job.Status = "resolved"
		job.EndedAt = e.At.UTC()
	}
	writeReceipt(w, c.dispatchEvent(r.Context(), job, now, false))
}
