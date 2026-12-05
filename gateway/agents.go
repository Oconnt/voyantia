package gateway

import (
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"voyantia/model"
	"voyantia/orchestration"
	"voyantia/state"
)

type agentDefinition struct {
	Description string        `json:"description,omitempty"`
	Name        string        `json:"name"`
	Running     bool          `json:"running"`
	ModelID     string        `json:"model_id"`
	Applied     *modelProfile `json:"applied,omitempty"`
	Skills      []string      `json:"selected_skills"`
}

func (s controlSettings) primaryID() string {
	if s.PrimaryID != "" {
		return s.PrimaryID
	}
	return "sre"
}

func (s controlSettings) primary() agentDefinition {
	name := s.PrimaryName
	if name == "" {
		name = "SRE Agent"
	}
	p := s.AppliedProfile
	if p == nil && s.ActiveModel != "" {
		profile := s.Profiles[s.ActiveModel]
		p = &profile
	}
	return agentDefinition{Name: name, Running: s.Running, ModelID: s.ActiveModel, Applied: p, Skills: s.SelectedSkills, Description: s.PrimaryDescription}
}

func (c *control) agentList() map[string]map[string]any {
	defs := maps.Clone(c.settings.Additional)
	if defs == nil {
		defs = make(map[string]agentDefinition)
	}
	if !c.settings.PrimaryDeleted {
		defs[c.settings.primaryID()] = c.settings.primary()
	}
	list := make(map[string]map[string]any, len(defs))
	for id, d := range defs {
		name := ""
		pending := false
		if d.Applied != nil {
			name = d.Applied.Name
			pending = *d.Applied != c.settings.Profiles[d.ModelID]
		} else if c.environment != nil {
			name = c.environment.Name()
		}
		list[id] = map[string]any{"ingress": c.settings.ingressFor(id), "name": d.Name, "description": d.Description, "running": d.Running, "model": name, "active_model": d.ModelID, "selected_skills": d.Skills, "model_changes_pending": pending}
	}
	return list
}

func (c *control) buildAdditional(settings controlSettings, d agentDefinition) (*orchestration.SREAgent, error) {
	llm := c.environment
	if d.Applied != nil {
		var err error
		llm, err = model.New(c.ctx, d.Applied.config())
		if err != nil {
			return nil, err
		}
	}
	if d.Running && llm == nil {
		return nil, errors.New("请先配置模型")
	}
	settings.SelectedSkills = d.Skills
	agent, _, err := c.prepare(settings, llm)
	return agent, err
}

// Called with the control mutex held. Persist before changing workers.
func (c *control) updateAgent(w http.ResponseWriter, req controlAction) {
	next := c.settings
	id := req.AgentID
	if id == "" {
		id = next.primaryID()
	}
	primary := id == next.primaryID() && !next.PrimaryDeleted
	def, found := next.Additional[id]
	if primary {
		def = next.primary()
		found = true
	}
	if req.Action == "create_agent" {
		id = rand.Text()
		primary = next.PrimaryDeleted
		def = agentDefinition{Skills: []string{}}
		if !next.PrimaryDeleted {
			current := next.primary()
			def.ModelID, def.Applied = current.ModelID, current.Applied
		}
	} else if !found {
		writeError(w, 404, "Agent 不存在")
		return
	}
	switch req.Action {
	case "create_agent", "edit_agent":
		name := strings.TrimSpace(req.Name)
		if name == "" || utf8.RuneCountInString(name) > 80 {
			writeError(w, 400, "Agent 名称须为 1 至 80 个字符")
			return
		}
		for other, row := range c.agentList() {
			if other != id && strings.EqualFold(row["name"].(string), name) {
				writeError(w, 409, "Agent 名称已存在")
				return
			}
		}
		if utf8.RuneCountInString(req.Description) > 500 {
			writeError(w, 400, "说明最多 500 个字符")
			return
		}
		def.Description = strings.TrimSpace(req.Description)
		def.Name = name
	case "start", "restart":
		def.Running = true
	case "stop":
		def.Running = false
	case "select_skills":
		if req.SelectedSkills == nil {
			writeError(w, 400, "请提供技能列表")
			return
		}
		for _, name := range req.SelectedSkills {
			if _, ok := next.Documents[name]; !ok {
				writeError(w, 400, "请选择已安装的技能")
				return
			}
		}
		slices.Sort(req.SelectedSkills)
		def.Skills = slices.Compact(req.SelectedSkills)
	}
	group := c.others[id]
	if primary {
		group = &c.workerGroup
	}
	if group == nil {
		group = new(workerGroup)
	}
	next.Additional = maps.Clone(next.Additional)
	if req.Action == "delete_agent" {
		for _, def := range next.Workflows {
			for _, node := range def.AgentNodes() {
				if node.Agent == id {
					writeError(w, 409, "请先在工作流「"+def.Name+"」中替换或移除此 Agent")
					return
				}
			}
		}
		if backend, ok := c.store.(state.RoutedBackend); ok {
			busy, err := backend.AgentBusy(c.ctx, id)
			if err != nil {
				writeError(w, 503, "无法检查 Agent 队列")
				return
			}
			if busy {
				writeError(w, 409, "请先启动 Agent 处理完专属队列，再删除")
				return
			}
		}
		next.Ingress = maps.Clone(next.Ingress)
		delete(next.Ingress, id)
		next.WebhookServices = maps.Clone(next.WebhookServices)
		delete(next.WebhookServices, id)
		if primary {
			next.PrimaryDeleted = true
			next.PrimaryName = ""
			next.PrimaryDescription = ""
			next.Running = false
			next.ActiveModel = ""
			next.AppliedProfile = nil
			next.SelectedSkills = nil
		} else {
			delete(next.Additional, id)
		}
		if !c.persistSettings(w, next) {
			return
		}
		c.closeStreams(id)
		group.stop()
		group.agent.Store(nil)
		if primary {
			c.llm = nil
		} else {
			delete(c.others, id)
		}
	} else {
		var item *orchestration.SREAgent
		var err error
		if primary {
			next.PrimaryID = id
			next.PrimaryDeleted = false
			next.PrimaryName = def.Name
			next.PrimaryDescription = def.Description
			next.Running = def.Running
			next.SelectedSkills = def.Skills
			llm := c.llm
			if req.Action == "create_agent" {
				llm = c.environment
			}
			if llm == nil && def.Running {
				writeError(w, 409, "请先配置模型")
				return
			}
			item, _, err = c.prepare(next, llm)
		} else {
			if next.Additional == nil {
				next.Additional = make(map[string]agentDefinition)
			}
			next.Additional[id] = def
			item, err = c.buildAdditional(next, def)
		}
		if err != nil {
			writeError(w, 400, "请检查 Agent 的模型及技能配置")
			return
		}
		if !c.persistSettings(w, next) {
			return
		}
		if primary && req.Action == "create_agent" {
			c.llm = c.environment
		}
		if !primary {
			c.others[id] = group
		}
		if req.Action == "restart" || !def.Running {
			group.stop()
		}
		group.agent.Store(item)
		if def.Running {
			group.run(id, c.ctx, c.store, c.cfg.Workers, c.log)
		}
	}
	writeJSON(w, 200, map[string]any{"revision": c.settings.Revision, "agent_id": id})
}
