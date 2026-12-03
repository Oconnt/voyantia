package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"voyantia/orchestration/closedloop"
	"voyantia/state"
)

// Both gateway transports accept the same envelope. AgentID is optional.
type gatewayEvent struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Source  string          `json:"source"`
	AgentID string          `json:"agent_id"`
	Service string          `json:"service"`
	Name    string          `json:"name"`
	Message string          `json:"message"`
	Time    time.Time       `json:"time"`
	At      time.Time       `json:"at"` // original per-agent stream
	Payload json.RawMessage `json:"payload"`
}

func (e gatewayEvent) normalize(target string, legacy bool, now time.Time) (state.Event, error) {
	if target != "" && e.AgentID != "" && target != e.AgentID {
		return state.Event{}, errors.New("事件目标与接入地址不一致")
	}
	if target == "" {
		target = e.AgentID
	}
	legacyFrame := legacy && e.Type == "" && e.Source == ""
	if legacyFrame {
		e.Source = "stream"
		e.Type = "alert"
	}
	if e.Type != "alert" && e.Type != "message" {
		return state.Event{}, errors.New("type 须为 alert 或 message")
	}
	if !namePattern.MatchString(e.ID) || len(e.Message) > 16384 || strings.TrimSpace(e.Message) == "" || len(e.Payload) > 65536 {
		return state.Event{}, errors.New("需要有效 id、1 至 16384 字节的 message，payload 上限 64 KiB")
	}
	if !servicePattern.MatchString(e.Source) {
		return state.Event{}, errors.New("需要有效的 source")
	}
	if e.Type == "alert" && (e.Service == "" || e.Name == "") {
		return state.Event{}, errors.New("告警需要 service 和 name")
	}
	if (e.Service != "" && !servicePattern.MatchString(e.Service)) || (e.Name != "" && !namePattern.MatchString(e.Name)) {
		return state.Event{}, errors.New("无效的 service 或 name")
	}
	at := e.Time
	if at.IsZero() {
		at = e.At
	}
	if at.IsZero() {
		at = now
	}
	if at.After(now.Add(5 * time.Minute)) {
		return state.Event{}, errors.New("事件时间超前")
	}
	parts := []string{"event", e.Source, e.Type, target, e.Service, e.ID}
	if legacyFrame {
		parts = []string{"stream", target, e.Service, e.ID}
	}
	return e.job(target, at, parts), nil
}

func (e gatewayEvent) job(target string, at time.Time, identity []string) state.Event {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(identity, "\x00"))))
	status := "received"
	if e.Type == "alert" {
		status = "firing"
	}
	return state.Event{
		ID: key, CorrelationID: key, EventID: e.ID, EventType: e.Type, Source: e.Source,
		AgentID: target, Service: e.Service, Name: e.Name, Status: status,
		Message: redact(e.Message), Payload: e.Payload, StartedAt: at.UTC(),
	}
}

// A copied URL can pin the recipient for clients that cannot change their payload.
func ingressTarget(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("agent")
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, 400, "无效的查询参数")
		return "", false
	}
	if strings.HasPrefix(r.URL.Path, "/v1/gateway/") {
		for key := range query {
			if key != "agent_id" {
				writeError(w, 400, "接入地址仅支持 agent_id 查询参数")
				return "", false
			}
		}
	}
	if values, ok := query["agent_id"]; ok {
		if len(values) != 1 || !namePattern.MatchString(values[0]) || (id != "" && id != values[0]) {
			writeError(w, 400, "无效或冲突的 agent_id")
			return "", false
		}
		id = values[0]
	}
	return id, true
}

func (c *control) gatewayWebhook(w http.ResponseWriter, r *http.Request) {
	id, ok := ingressTarget(w, r)
	if !ok {
		return
	}
	var raw json.RawMessage
	if !readJSON(w, r, &raw, false) {
		return
	}
	var format struct {
		Event   json.RawMessage `json:"event"`
		Version string          `json:"version"`
		AgentID string          `json:"agent_id"`
	}
	if err := json.Unmarshal(raw, &format); err == nil && format.Version != "" {
		if id != "" && format.AgentID != "" && id != format.AgentID {
			writeError(w, 400, "事件目标与接入地址不一致")
			return
		}
		if id == "" {
			id = format.AgentID
		}
		var batch webhook
		if err := json.Unmarshal(raw, &batch); err != nil {
			writeError(w, 400, "无效的 Alertmanager 通知")
			return
		}
		c.enqueueAlertmanager(w, r, batch, id)
		return
	}
	if len(format.Event) > 0 {
		c.pagerDuty(w, r, raw, id)
		return
	}
	reply := c.acceptGatewayEvent(r.Context(), id, raw, false)
	writeReceipt(w, reply)
}

func writeReceipt(w http.ResponseWriter, reply eventReceipt) {
	if reply.Status == 503 {
		w.Header().Set("Retry-After", "30")
	}
	writeJSON(w, reply.Status, reply)
}

func (c *control) acceptGatewayEvent(ctx context.Context, id string, raw []byte, stream bool) eventReceipt {
	var e gatewayEvent
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if !utf8.Valid(raw) || !json.Valid(raw) || dec.Decode(&e) != nil {
		return eventReceipt{Status: 400, Error: "无效的 JSON 事件"}
	}
	now := time.Now().UTC()
	job, err := e.normalize(id, stream && id != "", now)
	if err != nil {
		return eventReceipt{Status: 400, Error: err.Error()}
	}
	return c.dispatchEvent(ctx, job, now, stream)
}

func (c *control) dispatchEvent(ctx context.Context, job state.Event, now time.Time, stream bool) eventReceipt {
	c.mu.Lock()
	defer c.mu.Unlock()
	if job.EventType == "alert" {
		if _, ok := c.settings.Services[job.Service]; !ok {
			return eventReceipt{Status: 400, Error: "服务未登记"}
		}
	}
	jobs := []state.Event{job}
	if code, msg := c.routeBatch(ctx, jobs, now, stream); code != 0 {
		return eventReceipt{Status: code, Error: msg}
	}
	return eventReceipt{Status: 202, ID: jobs[0].ID, AgentID: jobs[0].AgentID}
}

// Caller holds c.mu from registry snapshot through commit. Storage's unique incident ID
// additionally protects redeliveries across processes; the first committed owner wins.
func (c *control) routeBatch(ctx context.Context, jobs []state.Event, now time.Time, stream bool) (int, string) {
	if _, ok := c.store.(state.RoutedBackend); !ok {
		return 503, "存储后端未实现定向队列"
	}
	var candidates []string
	add := func(id string, running bool) {
		opt := c.settings.ingressFor(id)
		if running && ((stream && opt.WebSocket) || (!stream && opt.Webhook)) {
			candidates = append(candidates, id)
		}
	}
	if !c.settings.PrimaryDeleted {
		add(c.settings.primaryID(), c.settings.Running)
	}
	for id, def := range c.settings.Additional {
		add(id, def.Running)
	}
	for i := range jobs {
		if c.ax != nil {
			jobs[i].Tenant = c.ax.Config.Tenant
			jobs[i].ID = closedloop.Digest([]byte(jobs[i].Tenant + "\x00" + jobs[i].ID))
			jobs[i].CorrelationID = closedloop.Digest([]byte(jobs[i].Tenant + "\x00" + jobs[i].CorrelationID))
		}
		job := jobs[i]
		if job.AgentID != "" {
			if status, msg := c.checkIngressTarget(job.AgentID, stream); status != 0 {
				return status, msg
			}
			continue
		}
		if len(candidates) > 0 {
			jobs[i].AgentID = candidates[rand.IntN(len(candidates))]
			continue
		}
		// Even an empty pool must acknowledge a previously committed event.
		saved, err := c.store.Get(ctx, job.ID)
		if errors.Is(err, state.ErrNotFound) {
			return 503, "当前没有运行中且开启此接入方式的 Agent，请稍后重试"
		}
		if err != nil {
			return 503, "读取事件失败"
		}
		jobs[i].AgentID = saved.AgentID
	}
	if err := c.enqueueAssigned(ctx, jobs, now); err != nil {
		if errors.Is(err, state.ErrQueueFull) {
			return 503, "事件队列已满"
		}
		return 503, "事件存储不可用"
	}
	for i := range jobs {
		saved, err := c.store.Get(ctx, jobs[i].ID)
		if err != nil {
			return 503, "无法确认事件归属，请使用相同 id 重试"
		}
		jobs[i].AgentID = saved.AgentID
	}
	return 0, ""
}
