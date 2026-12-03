package gateway

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"voyantia/state"
)

type ingressOptions struct {
	Webhook   bool `json:"webhook"`
	WebSocket bool `json:"websocket"`
}

func (s controlSettings) ingressFor(id string) ingressOptions {
	if opts, ok := s.Ingress[id]; ok {
		return opts
	}
	return ingressOptions{Webhook: true}
}

func (s controlSettings) hasAgent(id string) bool {
	if id == s.primaryID() && !s.PrimaryDeleted {
		return true
	}
	_, ok := s.Additional[id]
	return ok
}

func (c *control) configureIngress(w http.ResponseWriter, req controlAction) {
	if !c.settings.hasAgent(req.AgentID) {
		writeError(w, 404, "Agent 不存在")
		return
	}
	if req.Ingress == nil {
		writeError(w, 400, "缺少接入配置")
		return
	}
	next := c.settings
	next.Ingress = maps.Clone(next.Ingress)
	if next.Ingress == nil {
		next.Ingress = make(map[string]ingressOptions)
	}
	next.Ingress[req.AgentID] = *req.Ingress
	if !c.persistSettings(w, next) {
		return
	}
	if !req.Ingress.WebSocket {
		c.closeStreams(req.AgentID)
	}
	writeJSON(w, 200, map[string]uint64{"revision": c.settings.Revision})
}

func (c *control) closeStreams(id string) {
	for conn, owner := range c.streams {
		if owner == id {
			_ = conn.Close()
		}
	}
}

// Called under c.mu so deletion and intake cannot race.
func (c *control) checkIngressTarget(id string, stream bool) (int, string) {
	if id == "" {
		return 0, ""
	}
	if !c.settings.hasAgent(id) {
		return 404, "Agent 不存在"
	}
	opts := c.settings.ingressFor(id)
	if (stream && !opts.WebSocket) || (!stream && !opts.Webhook) {
		return 403, "此 Agent 已关闭该接入方式"
	}
	if _, ok := c.store.(state.RoutedBackend); !ok {
		return 503, "存储后端未实现定向队列"
	}
	return 0, ""
}

func (c *control) enqueueAlertmanager(w http.ResponseWriter, r *http.Request, envelope webhook, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if code, msg := c.checkIngressTarget(id, false); code != 0 {
		writeError(w, code, msg)
		return
	}
	g := Gateway{store: c.store, services: c.settings.Services, capacity: c.cfg.Capacity, log: c.log, routeAlerts: func(ctx context.Context, jobs []state.Alert, now time.Time) (int, string) {
		return c.routeBatch(ctx, jobs, now, false)
	}}
	g.enqueueWebhook(w, r, envelope, id)
}

type eventReceipt struct {
	AgentID string `json:"agent_id,omitempty"`
	Status  int    `json:"status"`
	ID      string `json:"incident_id,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (c *control) agentStream(w http.ResponseWriter, r *http.Request) {
	id, ok := ingressTarget(w, r)
	if !ok {
		return
	}
	c.mu.Lock()
	if code, msg := c.checkIngressTarget(id, true); code != 0 {
		c.mu.Unlock()
		writeError(w, code, msg)
		return
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		c.mu.Unlock()
		return
	}
	if c.streams == nil {
		c.streams = make(map[*websocket.Conn]string)
	}
	c.streams[conn] = id
	c.mu.Unlock()
	stop := context.AfterFunc(c.ctx, func() { _ = conn.Close() })
	defer func() { stop(); _ = conn.Close(); c.mu.Lock(); delete(c.streams, conn); c.mu.Unlock() }()
	conn.SetReadLimit(bodyLimit)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		reply := eventReceipt{Status: 400, Error: "请发送 JSON 文本消息"}
		if kind == websocket.TextMessage {
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			if c.cfg.OAuth != (OAuthConfig{}) {
				ok, err := c.cfg.OAuth.permits(ctx, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "alerts:write")
				if err != nil || !ok {
					cancel()
					return
				}
			}
			reply = c.acceptGatewayEvent(ctx, id, raw, true)
			cancel()
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if conn.WriteJSON(reply) != nil {
			return
		}
	}
}
