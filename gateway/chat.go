package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"voyantia/orchestration"
)

func (c *control) chat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message string                   `json:"message"`
		History []orchestration.ChatTurn `json:"history"`
	}
	if !readJSON(w, r, &req, true) {
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" || len(req.Message) > 16384 || len(req.History) > 10 {
		writeError(w, 400, "消息为空或超出长度限制")
		return
	}
	size := 0
	for _, t := range req.History {
		size += len(t.Question) + len(t.Reply)
		if strings.TrimSpace(t.Question) == "" || strings.TrimSpace(t.Reply) == "" || size > 131072 {
			writeError(w, 400, "对话上下文无效或过长")
			return
		}
	}
	id := r.PathValue("agent")
	c.mu.Lock()
	exists := c.settings.hasAgent(id)
	a := c.runtimeFor(id)
	c.mu.Unlock()
	if !exists {
		writeError(w, 404, "Agent 已删除")
		return
	}
	if a == nil {
		writeError(w, 409, "请先为此 Agent 启用模型")
		return
	}
	c.replyToChat(w, r, a, req.History, req.Message)
}

// Caller holds c.mu.
func (c *control) runtimeFor(id string) *orchestration.SREAgent {
	group := c.others[id]
	if id == c.settings.primaryID() {
		group = &c.workerGroup
	}
	var a *orchestration.SREAgent
	if group != nil {
		a = group.agent.Load()
	}
	return a
}

func (c *control) replyToChat(w http.ResponseWriter, r *http.Request, a *orchestration.SREAgent, history []orchestration.ChatTurn, message string) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(95 * time.Second))
	reply, err := a.Chat(r.Context(), history, message)
	if err != nil {
		if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			writeError(w, 504, "模型回复超时，请重试")
			return
		}
		writeError(w, 502, "Agent 未能生成回复，请检查模型连接后重试")
		return
	}
	writeJSON(w, 200, map[string]string{"reply": reply})
}
