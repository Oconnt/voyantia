package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/genai"
	"voyantia/model"
)

type modelProfile struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
	BaseURL  string `json:"base_url,omitempty"`
	Key      string `json:"api_key,omitempty"`
}

func (p modelProfile) config() model.Config {
	return model.Config{Provider: p.Provider, Name: p.Name, APIKey: p.Key, BaseURL: p.BaseURL}
}

func (s controlSettings) public() controlSettings {
	s.WebhookServices = publicHooks(s.WebhookServices)
	s.Workflows = nil
	s.Additional = nil
	s.AppliedProfile = nil
	s.Profiles = maps.Clone(s.Profiles)
	for id, p := range s.Profiles {
		p.Key = ""
		s.Profiles[id] = p
	}
	return s
}

func (c *control) restoreModel() error {
	c.environment = c.llm
	if c.environment == nil && c.cfg.Model.APIKey != "" {
		var err error
		c.environment, err = model.New(c.ctx, c.cfg.Model)
		if err != nil {
			return err
		}
	}
	if c.settings.PrimaryDeleted {
		c.llm = nil
		c.settings.Running = false
		return nil
	}
	c.llm = c.environment
	if id := c.settings.ActiveModel; id != "" {
		p, ok := c.settings.Profiles[id]
		if !ok {
			return fmt.Errorf("active model profile is missing")
		}
		var err error
		if c.settings.AppliedProfile != nil {
			p = *c.settings.AppliedProfile
		}
		c.llm, err = model.New(c.ctx, p.config())
		return err
	}
	if c.llm == nil {
		c.settings.Running = false
	}
	return nil
}

const probeTokenLimit = 128

func probeModel(ctx context.Context, llm adkmodel.LLM) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req := &adkmodel.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText("Reply with OK.", genai.RoleUser)},
		Config:   &genai.GenerateContentConfig{MaxOutputTokens: probeTokenLimit},
	}
	for event, err := range llm.GenerateContent(ctx, req, false) {
		if err != nil {
			if reason := model.CallFailureReason(err); reason != "" {
				return errors.New(reason)
			}
			return errors.New("无法解析模型服务的回复，请核对服务地址和接口协议")
		}
		if event == nil {
			continue
		}
		switch {
		case event.ErrorCode == "MAX_TOKENS":
			return fmt.Errorf("模型输出已达到测试上限（%d token，含推理），回复被截断", probeTokenLimit)
		case event.FinishReason == genai.FinishReasonSafety || event.ErrorCode == "SAFETY":
			return errors.New("模型服务拦截了测试请求")
		case event.ErrorCode != "":
			return errors.New("模型服务返回了错误事件")
		}
		if event.Content != nil {
			for _, part := range event.Content.Parts {
				if part != nil && !part.Thought && strings.TrimSpace(part.Text) != "" {
					return nil
				}
			}
		}
		if event.FinishReason == genai.FinishReasonMaxTokens {
			return fmt.Errorf("模型输出已达到测试上限（%d token，含推理），回复被截断", probeTokenLimit)
		}
	}
	return errors.New("模型服务已响应，但没有返回可用正文")
}

func (c *control) configureModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AgentID  string        `json:"agent_id"`
		Revision uint64        `json:"revision"`
		Action   string        `json:"action"`
		ID       string        `json:"id"`
		Profile  *modelProfile `json:"profile"`
	}
	if !readJSON(w, r, &req, true) {
		return
	}
	if req.Action != "test" && req.Action != "activate" && req.Action != "save" {
		writeError(w, 400, "未知模型操作")
		return
	}
	if req.Action == "save" && req.Profile == nil || req.Action == "activate" && req.Profile != nil {
		writeError(w, 400, "请先保存模型，再到 Agent 的模型配置页启用")
		return
	}
	c.mu.Lock()
	snapshot := c.settings
	candidate := c.environment
	c.mu.Unlock()
	if req.Revision != snapshot.Revision {
		writeError(w, 409, "配置已更新，请刷新后重试")
		return
	}
	target := req.AgentID
	if target == "" {
		target = snapshot.primaryID()
	}
	primary := target == snapshot.primaryID() && !snapshot.PrimaryDeleted
	if req.Action == "activate" && !primary {
		if _, ok := snapshot.Additional[target]; !ok {
			writeError(w, 404, "请先选择 Agent")
			return
		}
	}
	profile, found := snapshot.Profiles[req.ID]
	if req.ID != "" && !found {
		writeError(w, 404, "模型配置不存在")
		return
	}
	if req.Profile != nil {
		draft := *req.Profile
		draft.Name = strings.TrimSpace(draft.Name)
		draft.BaseURL = strings.TrimSpace(draft.BaseURL)
		draft.Key = strings.TrimSpace(draft.Key)
		if draft.Key == "" && found && draft.Provider == profile.Provider && draft.BaseURL == profile.BaseURL {
			draft.Key = profile.Key
		}
		profile = draft
	}
	if req.Profile != nil || found {
		var err error
		candidate, err = model.New(c.ctx, profile.config())
		if err != nil {
			writeError(w, 400, "请检查厂商、模型名称、API Key 和服务地址。更改厂商或地址后需重新输入密钥。")
			return
		}
	}
	if candidate == nil {
		writeError(w, 400, "未配置模型")
		return
	}
	if req.Action != "save" {
		if err := probeModel(r.Context(), candidate); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	if req.Action == "test" {
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if req.Revision != c.settings.Revision {
		writeError(w, 409, "配置已更新，请刷新后重试")
		return
	}
	next := c.settings
	if req.Action == "save" {
		next.Profiles = maps.Clone(next.Profiles)
		if next.Profiles == nil {
			next.Profiles = make(map[string]modelProfile)
		}
		if req.ID == "" {
			req.ID = rand.Text()
		}
		if req.ID == next.ActiveModel {
			applied := next.AppliedProfile
			if applied == nil {
				previous := next.Profiles[req.ID]
				applied = &previous
			}
			next.AppliedProfile = applied
			if *applied == profile {
				next.AppliedProfile = nil
			}
		}
		next.Profiles[req.ID] = profile
		if c.persistSettings(w, next) {
			writeJSON(w, 200, map[string]any{"id": req.ID, "revision": c.settings.Revision})
		}
		return
	}
	if !primary {
		def := next.Additional[target]
		def.ModelID = req.ID
		def.Applied = nil
		if found {
			def.Applied = &profile
		}
		view := next
		view.SelectedSkills = def.Skills
		item, _, err := c.prepare(view, candidate)
		if err != nil {
			writeError(w, 400, "无法初始化 Agent")
			return
		}
		next.Additional = maps.Clone(next.Additional)
		next.Additional[target] = def
		if !c.persistSettings(w, next) {
			return
		}
		c.others[target].agent.Store(item)
		writeJSON(w, 200, map[string]uint64{"revision": c.settings.Revision})
		return
	}
	next.ActiveModel = req.ID
	next.AppliedProfile = nil
	agent, routes, err := c.prepare(next, candidate)
	if err != nil {
		writeError(w, 400, "无法使用此模型初始化 Agent")
		return
	}
	if !c.persistSettings(w, next) {
		return
	}
	c.llm = candidate
	c.agent.Store(agent)
	c.routes.Store(&routes)
	c.log.Info("agent model switched", "revision", c.settings.Revision)
	writeJSON(w, 200, map[string]uint64{"revision": c.settings.Revision})
}

func (c *control) persistSettings(w http.ResponseWriter, next controlSettings) bool {
	next.Revision++
	if err := saveControl(c.cfg.ControlFile, next); err != nil {
		writeError(w, 503, "配置保存失败，请检查配置目录权限")
		return false
	}
	c.settings = next
	return true
}
