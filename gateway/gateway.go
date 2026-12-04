package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"voyantia/skills"
	"voyantia/state"
)

const bodyLimit = 1 << 20

var (
	servicePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	namePattern    = regexp.MustCompile(`^[A-Za-z0-9_:][A-Za-z0-9_.:-]{0,127}$`)
	idPattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type Gateway struct {
	routeAlerts   func(context.Context, []state.Alert, time.Time) (int, string)
	oauth         OAuthConfig
	metricsToken  [32]byte
	store         state.Backend
	services      map[string]skills.Runbook
	webhookToken  [32]byte
	operatorToken [32]byte
	changeToken   [32]byte
	capacity      int
	log           *slog.Logger
}

func NewGateway(store state.Backend, cfg Config, logger *slog.Logger) http.Handler {
	g := &Gateway{oauth: cfg.OAuth,
		metricsToken: sha256.Sum256([]byte(cfg.MetricsToken)),
		store:        store, services: cfg.Services, capacity: cfg.Capacity, log: logger,
		webhookToken:  sha256.Sum256([]byte(cfg.WebhookToken)),
		operatorToken: sha256.Sum256([]byte(cfg.OperatorToken)),
		changeToken:   sha256.Sum256([]byte(cfg.ChangeToken)),
	}
	mux := http.NewServeMux()
	mux.Handle("GET /ui/", frontendHandler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", g.ready)
	mux.HandleFunc("GET /metrics", g.authorize("metrics:read", g.metricsToken, g.metrics))
	mux.HandleFunc("POST /v1/alertmanager", g.authorize("alerts:write", g.webhookToken, g.alerts))
	mux.HandleFunc("POST /v1/changes", g.authorize("changes:write", g.changeToken, g.change))
	mux.HandleFunc("GET /v1/incidents", g.authorize("incidents:read", g.operatorToken, g.list))
	mux.HandleFunc("GET /v1/incidents/{id}", g.authorize("incidents:read", g.operatorToken, g.get))
	mux.HandleFunc("POST /v1/incidents/{id}/retry", g.authorize("incidents:retry", g.operatorToken, g.retry))
	return mux
}

func (g *Gateway) authorize(scope string, expected [32]byte, next http.HandlerFunc) http.HandlerFunc {
	return g.authorizeWithTimeout(scope, expected, 8*time.Second, next)
}

func (g *Gateway) authorizeWithTimeout(scope string, expected [32]byte, timeout time.Duration, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		digest := sha256.Sum256([]byte(raw))
		allowed := subtle.ConstantTimeCompare(digest[:], expected[:]) == 1
		if g.oauth != (OAuthConfig{}) && ok && raw != "" {
			var err error
			allowed, err = g.oauth.permits(r.Context(), raw, scope)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "identity provider unavailable")
				return
			}
		}
		if !ok || raw == "" || !allowed {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if timeout == 0 {
			next(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}

type webhook struct {
	Version   string `json:"version"`
	Truncated int    `json:"truncatedAlerts"`
	Alerts    []struct {
		Status      string            `json:"status"`
		Labels      map[string]string `json:"labels"`
		StartsAt    time.Time         `json:"startsAt"`
		EndsAt      time.Time         `json:"endsAt"`
		Fingerprint string            `json:"fingerprint"`
	} `json:"alerts"`
}

func (g *Gateway) alerts(w http.ResponseWriter, r *http.Request) {
	var envelope webhook
	if !readJSON(w, r, &envelope, false) {
		return
	}
	g.enqueueWebhook(w, r, envelope, "")
}
func (g *Gateway) enqueueWebhook(w http.ResponseWriter, r *http.Request, envelope webhook, agentID string) {
	if envelope.Version != "4" || len(envelope.Alerts) == 0 || len(envelope.Alerts) > 100 || envelope.Truncated < 0 {
		writeError(w, http.StatusBadRequest, "expected Alertmanager webhook v4 with 1 to 100 alerts")
		return
	}
	now := time.Now().UTC()
	accepted := make([]string, 0, len(envelope.Alerts))
	jobs := make([]state.Alert, 0, len(envelope.Alerts))
	ignored := 0
	for _, item := range envelope.Alerts {
		service := item.Labels["service"]
		if _, ok := g.services[service]; !ok {
			ignored++
			continue
		}
		name := item.Labels["alertname"]
		if !namePattern.MatchString(name) || item.StartsAt.IsZero() || item.StartsAt.After(now.Add(5*time.Minute)) ||
			(item.Status != "firing" && item.Status != "resolved") ||
			(item.Status == "resolved" && (item.EndsAt.Before(item.StartsAt) || item.EndsAt.After(now.Add(5*time.Minute)))) {
			writeError(w, http.StatusBadRequest, "invalid alertname, status or timestamps")
			return
		}
		if item.Fingerprint != "" && !namePattern.MatchString(item.Fingerprint) {
			writeError(w, http.StatusBadRequest, "invalid alert fingerprint")
			return
		}
		fingerprint := item.Fingerprint
		if fingerprint == "" {
			labels, _ := json.Marshal(item.Labels)
			fingerprint = fmt.Sprintf("%x", sha256.Sum256(labels))
		}
		identity := []string{service, name, fingerprint, item.StartsAt.UTC().Format(time.RFC3339Nano)}
		if agentID != "" {
			identity = append(identity, agentID)
		}
		correlation := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(identity, "\x00"))))
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(correlation+":"+item.Status)))
		severity := item.Labels["severity"]
		if !namePattern.MatchString(severity) {
			severity = ""
		}
		job := state.Alert{EventType: "alert", Source: "alertmanager", EventID: id, AgentID: agentID, ID: id, CorrelationID: correlation, Service: service, Name: name, Status: item.Status, Severity: severity, StartedAt: item.StartsAt.UTC()}
		if item.Status == "resolved" {
			job.EndedAt = item.EndsAt.UTC()
		}
		jobs = append(jobs, job)
		accepted = append(accepted, id)
	}
	if len(jobs) > 0 {
		if g.routeAlerts != nil {
			if code, msg := g.routeAlerts(r.Context(), jobs, now); code != 0 {
				if code == 503 {
					w.Header().Set("Retry-After", "30")
				}
				writeError(w, code, msg)
				return
			}
		} else if err := g.store.Enqueue(r.Context(), jobs, now, g.capacity); err != nil {
			if errors.Is(err, state.ErrQueueFull) {
				w.Header().Set("Retry-After", "30")
				writeError(w, http.StatusServiceUnavailable, "incident queue is full")
			} else {
				g.storeError(w, err)
			}
			return
		}
	}
	if envelope.Truncated > 0 || ignored > 0 {
		g.log.Warn("alertmanager events omitted", "ignored", ignored, "truncated_upstream", envelope.Truncated)
	}
	reply := map[string]any{"ids": accepted, "ignored": ignored, "truncated_upstream": envelope.Truncated}
	if g.routeAlerts != nil {
		receipts := make([]eventReceipt, len(jobs))
		for i, job := range jobs {
			accepted[i] = job.ID
			receipts[i] = eventReceipt{Status: http.StatusAccepted, ID: job.ID, AgentID: job.AgentID}
		}
		reply["events"] = receipts
	}
	writeJSON(w, http.StatusAccepted, reply)
}

func (g *Gateway) change(w http.ResponseWriter, r *http.Request) {
	var c state.Change
	if !readJSON(w, r, &c, true) {
		return
	}
	c.Summary = strings.TrimSpace(c.Summary)
	if _, ok := g.services[c.Service]; !ok || !namePattern.MatchString(c.ID) || c.At.IsZero() ||
		c.At.After(time.Now().Add(5*time.Minute)) || c.Summary == "" || len(c.Summary) > 500 || !utf8.ValidString(c.Summary) {
		writeError(w, http.StatusBadRequest, "expected a known service, change ID, timestamp and summary up to 500 bytes")
		return
	}
	c.Summary = redact(c.Summary)
	accepted, err := g.store.RecordChange(r.Context(), c)
	switch {
	case err != nil:
		g.storeError(w, err)
	case !accepted:
		writeError(w, http.StatusConflict, "change ID already exists with different data")
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"id": c.ID})
	}
}

func (g *Gateway) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idPattern.MatchString(id) {
		writeError(w, http.StatusNotFound, "incident not found")
		return
	}
	item, err := g.store.Get(r.Context(), id)
	switch {
	case errors.Is(err, state.ErrNotFound):
		writeError(w, http.StatusNotFound, "incident not found")
	case err != nil:
		g.storeError(w, err)
	default:
		if backend, ok := g.store.(state.TaskBackend); ok {
			t, err := backend.Task(r.Context(), id)
			if err == nil {
				history, err := backend.History(r.Context(), id)
				if err != nil {
					g.storeError(w, err)
					return
				}
				deliveries, err := backend.Deliveries(r.Context(), id)
				if err != nil {
					g.storeError(w, err)
					return
				}
				var execution struct {
					Backend string `json:"backend"`
				}
				if err := json.Unmarshal(t.Snapshot, &execution); err != nil {
					g.storeError(w, err)
					return
				}
				if execution.Backend == "" {
					execution.Backend = "k8s"
				}
				writeJSON(w, 200, struct {
					state.Incident
					Workflow any `json:"workflow"`
				}{item, map[string]any{"backend": execution.Backend, "instance_id": t.InstanceID, "timeline": history, "report_digest": t.ReportDigest, "phase": t.Phase, "sandbox": t.Sandbox, "generation": t.Generation, "deadline": t.Deadline, "approval": t.Approval, "action": t.Action, "deliveries": deliveries}})
				return
			}
			if !errors.Is(err, state.ErrNotFound) {
				g.storeError(w, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func (g *Gateway) retry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idPattern.MatchString(id) {
		writeError(w, http.StatusNotFound, "incident not found")
		return
	}
	err := g.store.Retry(r.Context(), id, time.Now(), g.capacity)
	switch {
	case errors.Is(err, state.ErrNotFound):
		writeError(w, http.StatusNotFound, "incident not found")
	case errors.Is(err, state.ErrNotRetryable):
		writeError(w, http.StatusConflict, "only failed incidents can be retried")
	case errors.Is(err, state.ErrQueueFull):
		w.Header().Set("Retry-After", "30")
		writeError(w, http.StatusServiceUnavailable, "incident queue is full")
	case err != nil:
		g.storeError(w, err)
	default:
		g.log.Info("operator requeued incident", "id", id)
		writeJSON(w, http.StatusAccepted, map[string]string{"id": id, "state": "queued"})
	}
}

func (g *Gateway) list(w http.ResponseWriter, r *http.Request) {
	limit := 25
	query := r.URL.Query()
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "limit must be 1 to 100")
			return
		}
		limit = n
	}
	after, afterID := int64(math.MaxInt64), ""
	if cursor := query.Get("cursor"); cursor != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(cursor)
		at, id, ok := strings.Cut(string(decoded), ":")
		n, parseErr := strconv.ParseInt(at, 10, 64)
		if err != nil || !ok || parseErr != nil || n <= 0 || !idPattern.MatchString(id) {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		after, afterID = n, id
	}
	service := query.Get("service")
	if service != "" && !servicePattern.MatchString(service) {
		writeError(w, http.StatusBadRequest, "invalid service filter")
		return
	}
	items, err := g.store.List(r.Context(), service, after, afterID, limit+1)
	if err != nil {
		g.storeError(w, err)
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d:%s", last.CreatedAt.UnixMilli(), last.ID)))
	}
	writeJSON(w, http.StatusOK, map[string]any{"incidents": items, "next_cursor": next})
}

func (g *Gateway) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := g.store.Ready(ctx); err != nil {
		g.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (g *Gateway) metrics(w http.ResponseWriter, r *http.Request) {
	counts, err := g.store.Counts(r.Context())
	if err != nil {
		g.storeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprint(w, "# HELP voyantia_incidents Current incident records by processing state.\n# TYPE voyantia_incidents gauge\n")
	for _, state := range []string{"queued", "running", "completed", "failed"} {
		fmt.Fprintf(w, "voyantia_incidents{state=%q} %d\n", state, counts[state])
	}
	if tasks, ok := g.store.(state.TaskBackend); ok {
		values, err := tasks.TaskCounts(r.Context())
		if err == nil {
			for group, labels := range values {
				for key, n := range labels {
					fmt.Fprintf(w, "voyantia_ax_records{group=%q,state=%q} %d\n", group, key, n)
				}
			}
		}
	}
	fmt.Fprintf(w, "# TYPE voyantia_queue_capacity gauge\nvoyantia_queue_capacity %d\n", g.capacity)
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any, strict bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
	dec := json.NewDecoder(r.Body)
	if strict {
		dec.DisallowUnknownFields()
	}
	err := dec.Decode(dst)
	if err == nil {
		err = dec.Decode(new(json.RawMessage))
		if err == io.EOF {
			return true
		}
	}
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB")
	} else {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
	}
	return false
}

func (g *Gateway) storeError(w http.ResponseWriter, err error) {
	g.log.Error("incident store request failed", "error", err)
	writeError(w, http.StatusServiceUnavailable, "incident store unavailable")
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

var secrets = regexp.MustCompile(`(?i)(bearer[ \t]+[^\s,;]+|(?:password|passwd|token|api[_-]?key|secret)[ \t]*[:=][ \t]*[^\s,;]+)`)

func redact(text string) string { return secrets.ReplaceAllString(text, "[REDACTED]") }
