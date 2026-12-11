package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/adk/v2/model"
	"voyantia/orchestration"
	"voyantia/orchestration/closedloop"
	"voyantia/orchestration/workflow"
	"voyantia/skills"
	"voyantia/state"
)

// Storage changes take effect on the next process start, after the old backend closes.
type controlSettings struct {
	Workflows          map[string]workflow.Definition    `json:"workflows,omitempty"`
	WebhookServices    map[string]map[string]hookService `json:"webhook_services,omitempty"`
	Ingress            map[string]ingressOptions         `json:"agent_ingress,omitempty"`
	PrimaryID          string                            `json:"primary_agent_id,omitempty"`
	PrimaryDescription string                            `json:"primary_description,omitempty"`
	PrimaryName        string                            `json:"primary_agent_name,omitempty"`
	PrimaryDeleted     bool                              `json:"primary_agent_deleted,omitempty"`
	Additional         map[string]agentDefinition        `json:"additional_agents,omitempty"`
	Profiles           map[string]modelProfile           `json:"models,omitempty"`
	// AppliedProfile preserves the running configuration while its saved profile has pending edits.
	AppliedProfile *modelProfile             `json:"applied_profile,omitempty"`
	ActiveModel    string                    `json:"active_model,omitempty"`
	SelectedSkills []string                  `json:"selected_skills"`
	Documents      map[string]string         `json:"documents"`
	Revision       uint64                    `json:"revision"`
	Running        bool                      `json:"running"`
	Backend        string                    `json:"backend"`
	Services       map[string]skills.Runbook `json:"services"`
}

func loadControl(cfg Config) (controlSettings, error) {
	settings := controlSettings{Revision: 1, Running: true, Backend: cfg.Backend, Services: cfg.Services}
	b, err := os.ReadFile(cfg.ControlFile)
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	var saved controlSettings
	if err = json.Unmarshal(b, &saved); err != nil {
		return settings, err
	}
	if saved.Revision == 0 || saved.Services == nil || !slices.Contains(state.Backends(), saved.Backend) {
		return settings, errors.New("invalid dashboard configuration")
	}
	if err := validateDocuments(saved.Documents); err != nil {
		return settings, err
	}
	for _, def := range saved.Workflows {
		if _, err := workflow.Compile(def); err != nil {
			return saved, fmt.Errorf("工作流配置无效：%w", err)
		}
	}
	return saved, validateSkills(saved.Services)
}

func saveControl(path string, s controlSettings) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".voyantia-control-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(s)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

type control struct {
	assistantSlots chan struct{}
	workflowRuns   chan struct{}
	taskStore      state.WorkflowTaskBackend
	activeTasks    map[string]activeWorkflowTask
	taskWorkers    sync.WaitGroup
	tasksClosing   bool
	ax             *closedloop.Control
	streams        map[*websocket.Conn]string
	ctx            context.Context
	cfg            Config
	llm            model.LLM
	store          state.Backend
	log            *slog.Logger
	ingress        sync.RWMutex
	mu             sync.Mutex
	settings       controlSettings
	environment    model.LLM
	workerGroup
	others map[string]*workerGroup
	routes atomic.Pointer[http.Handler]
}

// Older configurations used every installed skill. An explicit empty list disables all of them.
func (s controlSettings) agentDocuments() map[string]string {
	if s.SelectedSkills == nil {
		return s.Documents
	}
	docs := make(map[string]string, len(s.SelectedSkills))
	for _, name := range s.SelectedSkills {
		if source, ok := s.Documents[name]; ok {
			docs[name] = source
		}
	}
	return docs
}

func (c *control) prepare(settings controlSettings, llm model.LLM) (*orchestration.SREAgent, http.Handler, error) {
	cfg := c.cfg
	cfg.Services = settings.Services
	if llm == nil {
		return nil, NewGateway(c.store, cfg, c.log), nil
	}
	a, err := orchestration.NewSREAgent(llm, orchestration.SREConfig{
		Documents: settings.agentDocuments(), Services: settings.Services, PrometheusURL: cfg.PrometheusURL, PrometheusToken: cfg.PrometheusToken,
		LokiURL: cfg.LokiURL, LokiToken: cfg.LokiToken, LokiTenant: cfg.LokiTenant,
	}, c.store)
	if err != nil {
		return nil, nil, err
	}
	return a, NewGateway(c.store, cfg, c.log), nil
}

type workerGroup struct {
	workers sync.WaitGroup
	cancel  context.CancelFunc
	agent   atomic.Pointer[orchestration.SREAgent]
}

func (c *control) start() {
	c.workerGroup.run(c.settings.primaryID(), c.ctx, c.store, c.cfg.Workers, c.log)
}
func (c *workerGroup) run(agentID string, parent context.Context, store state.Backend, workers int, log *slog.Logger) {
	if c.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	c.cancel = cancel
	for range workers {
		c.workers.Go(func() {
			orchestration.WorkFor(ctx, agentID, store, func(ctx context.Context, a state.Alert) (json.RawMessage, string, error) {
				return c.agent.Load().Investigate(ctx, a)
			}, log)
		})
	}
}

func (c *workerGroup) stop() {
	if c.cancel != nil {
		c.cancel()
		c.workers.Wait()
		c.cancel = nil
	}
}

func (c *control) handler() (http.Handler, error) {
	if err := c.restoreModel(); err != nil {
		return nil, err
	}
	agent, routes, err := c.prepare(c.settings, c.llm)
	if err != nil {
		return nil, err
	}
	c.agent.Store(agent)
	c.routes.Store(&routes)
	c.others = make(map[string]*workerGroup)
	for id, def := range c.settings.Additional {
		if def.Applied == nil && c.environment == nil {
			def.Running = false
			c.settings.Additional[id] = def
		}
		agent, err := c.buildAdditional(c.settings, def)
		if err != nil {
			return nil, err
		}
		group := new(workerGroup)
		group.agent.Store(agent)
		c.others[id] = group
	}
	mux := http.NewServeMux()
	guard := Gateway{oauth: c.cfg.OAuth, store: c.store, log: c.log, capacity: c.cfg.Capacity}
	auth := func(fn http.HandlerFunc) http.HandlerFunc {
		return guard.authorize("dashboard:manage", sha256.Sum256([]byte(c.cfg.AdminToken)), fn)
	}
	sessions := &dashboardSessions{entries: make(map[string]dashboardSession)}
	origin := http.NewCrossOriginProtection()
	alertKey := sha256.Sum256([]byte(c.cfg.WebhookToken))
	mux.HandleFunc("POST /v1/incidents/{id}/retry", guard.authorize("incidents:retry", sha256.Sum256([]byte(c.cfg.OperatorToken)), func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		job, err := c.store.Get(r.Context(), r.PathValue("id"))
		if err == nil && job.AgentID != "" && !c.settings.hasAgent(job.AgentID) {
			writeError(w, 409, "目标 Agent 已删除")
			return
		}
		if err != nil && !errors.Is(err, state.ErrNotFound) {
			guard.storeError(w, err)
			return
		}
		guard.retry(w, r)
	}))
	if c.ax != nil {
		mux.HandleFunc("GET /metrics", guard.authorize("metrics:read", sha256.Sum256([]byte(c.cfg.MetricsToken)), func(w http.ResponseWriter, r *http.Request) { guard.metrics(w, r); c.ax.WriteMetrics(r.Context(), w) }))
		mux.Handle("POST /v1/dashboard/incidents/{id}/cancel", origin.Handler(sessions.authenticate(auth(func(w http.ResponseWriter, r *http.Request) {
			if err := c.ax.Cancel(r.Context(), r.PathValue("id"), time.Now().UTC()); err != nil {
				writeError(w, 409, "当前阶段无法取消")
				return
			}
			writeJSON(w, 202, map[string]string{"status": "cancelled"})
		}))))
		mux.HandleFunc("POST /v1/ax/runtime/{id}/{operation}", c.ax.RuntimeHTTP)
		mux.HandleFunc("POST /v1/ax/approvals/feishu", c.ax.FeishuHTTP)
		mux.HandleFunc("POST /v1/ax/approvals", c.ax.ApprovalHTTP)
		mux.Handle("POST /v1/dashboard/incidents/{id}/deliveries/{channel}/retry", origin.Handler(sessions.authenticate(auth(c.retryDelivery))))
	}
	mux.HandleFunc("POST /v1/gateway/webhook", guard.authorize("alerts:write", alertKey, c.gatewayWebhook))
	mux.HandleFunc("GET /v1/gateway/stream", guard.authorizeWithTimeout("alerts:write", alertKey, 0, c.agentStream))
	mux.HandleFunc("POST /v1/alertmanager", guard.authorize("alerts:write", alertKey, c.gatewayWebhook))
	mux.HandleFunc("POST /v1/gateway/services/{agent}/{service}", c.serviceWebhook(true))
	mux.HandleFunc("POST /v1/agents/{agent}/webhook/{service}", c.serviceWebhook(false))
	mux.HandleFunc("POST /v1/agents/{agent}/webhook", guard.authorize("alerts:write", alertKey, c.gatewayWebhook))
	mux.HandleFunc("GET /v1/agents/{agent}/stream", guard.authorizeWithTimeout("alerts:write", alertKey, 0, c.agentStream))
	mux.Handle("POST /v1/dashboard/login", origin.Handler(auth(sessions.login)))
	mux.Handle("POST /v1/dashboard/logout", origin.Handler(http.HandlerFunc(sessions.logout)))
	mux.HandleFunc("GET /v1/dashboard", sessions.authenticate(auth(c.overview)))
	c.assistantSlots = make(chan struct{}, 4)
	mux.Handle("POST /v1/dashboard/assistant/chat", origin.Handler(sessions.authenticate(guard.authorizeWithTimeout("dashboard:manage", sha256.Sum256([]byte(c.cfg.AdminToken)), 120*time.Second, c.assistantChat(mux)))))
	c.workflowRuns = make(chan struct{}, 4)
	c.activeTasks = make(map[string]activeWorkflowTask)
	if c.taskStore == nil {
		c.taskStore, _ = c.store.(state.WorkflowTaskBackend)
	}
	const tasks = "/v1/dashboard/workflows/{id}/tasks"
	mux.Handle("POST "+tasks, origin.Handler(sessions.authenticate(auth(c.createWorkflowTask))))
	mux.HandleFunc("GET "+tasks, sessions.authenticate(auth(c.listWorkflowTasks)))
	mux.HandleFunc("GET "+tasks+"/{task}", sessions.authenticate(auth(c.getWorkflowTask)))
	mux.Handle("POST "+tasks+"/{task}/cancel", origin.Handler(sessions.authenticate(auth(c.cancelWorkflowTask))))
	mux.HandleFunc("GET /v1/dashboard/workflows", sessions.authenticate(auth(c.workflows)))
	mux.HandleFunc("GET /v1/dashboard/workflows/{id}", sessions.authenticate(auth(c.workflows)))
	for _, route := range []string{"POST /v1/dashboard/workflows", "PUT /v1/dashboard/workflows/{id}", "DELETE /v1/dashboard/workflows/{id}"} {
		mux.Handle(route, origin.Handler(sessions.authenticate(auth(c.changeWorkflow))))
	}
	mux.Handle("POST /v1/dashboard/workflows/{id}/run", origin.Handler(sessions.authenticate(guard.authorizeWithTimeout("dashboard:manage", sha256.Sum256([]byte(c.cfg.AdminToken)), maxWorkflowTimeout, c.runWorkflow))))
	market := skills.NewSkillsMP(c.cfg.SkillsMPKey)
	mux.HandleFunc("GET /v1/dashboard/market/search", sessions.authenticate(auth(marketSearch(market))))
	mux.HandleFunc("GET /v1/dashboard/market/preview", sessions.authenticate(auth(marketPreview(market))))
	mux.HandleFunc("GET /v1/dashboard/incidents", sessions.authenticate(auth(guard.list)))
	mux.HandleFunc("GET /v1/dashboard/incidents/{id}", sessions.authenticate(auth(guard.get)))
	mux.Handle("POST /v1/dashboard/agents/{agent}/chat", origin.Handler(sessions.authenticate(guard.authorizeWithTimeout("dashboard:manage", sha256.Sum256([]byte(c.cfg.AdminToken)), 90*time.Second, c.chat))))
	mux.Handle("POST /v1/dashboard/model", origin.Handler(sessions.authenticate(guard.authorizeWithTimeout("dashboard:manage", sha256.Sum256([]byte(c.cfg.AdminToken)), 25*time.Second, c.configureModel))))
	mux.Handle("POST /v1/dashboard", origin.Handler(sessions.authenticate(auth(c.update))))
	files := frontendHandler()
	protectedPage := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if sessions.lookup(r) == "" {
			login := "/ui/login.html"
			if r.URL.Path != "/ui/" {
				login += "?next=" + strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/ui/"), ".html")
			}
			if id := r.URL.Query().Get("agent"); id != "" && strings.Contains(login, "?next=") {
				login += "&agent=" + url.QueryEscape(id)
			}
			if r.URL.Path == "/ui/workflows.html" && workflowID.MatchString(r.URL.Query().Get("id")) {
				login += "&id=" + url.QueryEscape(r.URL.Query().Get("id"))
			}
			if r.URL.Path == "/ui/workflows.html" && r.URL.Query().Get("new") == "1" {
				login += "&new=1"
			}
			if r.URL.Path == "/ui/incidents.html" && idPattern.MatchString(r.URL.Query().Get("id")) {
				login += "&id=" + r.URL.Query().Get("id")
			}
			http.Redirect(w, r, login, http.StatusSeeOther)
			return
		}
		files.ServeHTTP(w, r)
	}
	mux.HandleFunc("GET /ui/{$}", protectedPage)
	mux.HandleFunc("GET /ui/agent-ingress.html", func(w http.ResponseWriter, r *http.Request) {
		target := "/ui/gateway.html"
		if id := r.URL.Query().Get("agent"); id != "" {
			target += "?agent=" + url.QueryEscape(id)
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	})
	for _, page := range []string{"incidents", "agent-model", "agent-skills", "gateway", "agent-chat", "workflows", "assistant"} {
		mux.HandleFunc("GET /ui/"+page+".html", protectedPage)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			c.ingress.RLock()
			defer c.ingress.RUnlock()
		}
		(*c.routes.Load()).ServeHTTP(w, r)
	})
	return mux, nil
}

func (c *control) overview(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts, err := c.store.Counts(r.Context())
	if err != nil {
		writeError(w, 503, "读取队列失败")
		return
	}
	modelName := ""
	if c.llm != nil {
		modelName = c.llm.Name()
	}
	envName := ""
	if c.environment != nil {
		envName = c.environment.Name()
	}
	backends := state.Backends()
	if c.ax != nil {
		backends = slices.DeleteFunc(backends, func(s string) bool { return s == "memory" })
	}
	writeJSON(w, 200, map[string]any{"agents": c.agentList(), "model_changes_pending": c.settings.AppliedProfile != nil, "environment_model": envName, "config": c.settings.public(), "library": documentIndex(map[string]string{"change-correlation": skills.ChangeCorrelation}), "library_documents": map[string]string{"change-correlation": skills.ChangeCorrelation}, "skill_index": documentIndex(c.settings.Documents), "active_backend": c.cfg.Backend, "backends": backends, "counts": counts, "workers": c.cfg.Workers, "model": modelName})
}

type controlAction struct {
	Hook           *hookInput      `json:"hook"`
	Ingress        *ingressOptions `json:"ingress"`
	Description    string          `json:"description"`
	AgentID        string          `json:"agent_id"`
	SelectedSkills []string        `json:"selected_skills"`
	Name           string          `json:"name"`
	Document       string          `json:"document"`
	Revision       uint64          `json:"revision"`
	Action         string          `json:"action"`
	Service        string          `json:"service"`
	Skill          skills.Runbook  `json:"skill"`
	Backend        string          `json:"backend"`
}

func (c *control) update(w http.ResponseWriter, r *http.Request) {
	var req controlAction
	if !readJSON(w, r, &req, true) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.settings
	if req.Revision != next.Revision {
		writeError(w, 409, "配置已更新，请刷新后重试")
		return
	}
	switch req.Action {
	case "create_hook", "update_hook", "delete_hook":
		c.configureHook(w, req)
		return
	case "set_ingress":
		c.configureIngress(w, req)
		return
	case "create_agent", "edit_agent", "delete_agent", "start", "restart", "stop", "select_skills":
		c.updateAgent(w, req)
		return
	}
	var agent *orchestration.SREAgent
	var routes http.Handler
	switch req.Action {
	case "storage":
		if c.ax != nil && req.Backend == "memory" {
			writeError(w, 400, "闭环任务需要持久化存储后端")
			return
		}
		if !slices.Contains(state.Backends(), req.Backend) {
			writeError(w, 400, "未知存储后端")
			return
		}
		next.Backend = req.Backend
	case "install_document", "update_document", "remove_document":
		next.Documents = maps.Clone(next.Documents)
		if next.Documents == nil {
			next.Documents = make(map[string]string)
		}
		if req.Action == "remove_document" {
			if _, ok := next.Documents[req.Name]; !ok {
				writeError(w, 404, "未安装此技能")
				return
			}
			delete(next.Documents, req.Name)
			if i := slices.Index(next.SelectedSkills, req.Name); i >= 0 {
				next.SelectedSkills = slices.Delete(slices.Clone(next.SelectedSkills), i, i+1)
			}
		} else {
			doc, err := skills.ParseDocument(req.Document)
			if err != nil {
				writeError(w, 400, err.Error())
				return
			}
			_, exists := next.Documents[doc.Name]
			if req.Action == "install_document" && exists {
				writeError(w, 409, "同名技能已安装")
				return
			}
			if req.Action == "update_document" && (!exists || doc.Name != req.Name) {
				writeError(w, 400, "编辑时请保留已安装技能的 name")
				return
			}
			next.Documents[doc.Name] = req.Document
		}
		if err := validateDocuments(next.Documents); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	case "save_skill", "delete_skill":
		next.Services = maps.Clone(next.Services)
		if req.Action == "delete_skill" {
			if _, ok := next.Services[req.Service]; !ok {
				writeError(w, 404, "未找到技能")
				return
			}
			c.ingress.Lock()
			defer c.ingress.Unlock()
			busy, err := c.serviceBusy(r.Context(), req.Service)
			if err != nil {
				writeError(w, 503, "无法读取事故队列")
				return
			}
			if busy {
				writeError(w, 409, "此服务仍有待处理或进行中的事故")
				return
			}
			delete(next.Services, req.Service)
		} else {
			next.Services[req.Service] = req.Skill
		}
		if err := validateSkills(next.Services); err != nil {
			writeError(w, 400, err.Error())
			return
		}

	default:
		writeError(w, 400, "未知管理操作")
		return
	}
	if req.Action == "save_skill" || req.Action == "delete_skill" || strings.HasSuffix(req.Action, "_document") {
		var err error
		agent, routes, err = c.prepare(next, c.llm)
		if err != nil {
			writeError(w, 400, "技能配置不可用")
			return
		}
	}
	rebuilt := make(map[string]*orchestration.SREAgent)
	if routes != nil {
		next.Additional = maps.Clone(next.Additional)
		for id, def := range next.Additional {
			if req.Action == "remove_document" {
				def.Skills = slices.DeleteFunc(slices.Clone(def.Skills), func(name string) bool { return name == req.Name })
				next.Additional[id] = def
			}
			item, err := c.buildAdditional(next, def)
			if err != nil {
				writeError(w, 400, "无法更新 Agent 配置")
				return
			}
			rebuilt[id] = item
		}
	}
	next.Revision++
	if err := saveControl(c.cfg.ControlFile, next); err != nil {
		c.log.Error("dashboard settings write failed", "error", err)
		writeError(w, 503, "配置保存失败，请检查配置目录权限")
		return
	}
	c.settings = next
	if routes != nil {
		c.agent.Store(agent)
		c.routes.Store(&routes)
	}
	for id, item := range rebuilt {
		c.others[id].agent.Store(item)
	}
	c.log.Info("dashboard updated", "action", req.Action, "revision", next.Revision)
	writeJSON(w, 200, map[string]uint64{"revision": next.Revision})
}

func (c *control) serviceBusy(ctx context.Context, service string) (bool, error) {
	before, id := int64(math.MaxInt64), ""
	for {
		items, err := c.store.List(ctx, service, before, id, 100)
		if err != nil {
			return false, err
		}
		for _, job := range items {
			if job.State == "queued" || job.State == "running" {
				return true, nil
			}
		}
		if len(items) < 100 {
			return false, nil
		}
		last := items[len(items)-1]
		before, id = last.CreatedAt.UnixMilli(), last.ID
	}
}

func validateDocuments(docs map[string]string) error {
	total := 0
	for name, raw := range docs {
		doc, err := skills.ParseDocument(raw)
		if err != nil {
			return err
		}
		if name != doc.Name {
			return fmt.Errorf("技能名与文档不一致")
		}
		total += len(raw)
	}
	if total > 65536 {
		return fmt.Errorf("已安装技能正文总量超过 64 KiB")
	}
	return nil
}
func documentIndex(docs map[string]string) []skills.Document {
	index := make([]skills.Document, 0, len(docs))
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		doc, _ := skills.ParseDocument(docs[name])
		index = append(index, doc)
	}
	return index
}
