# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Voyantia is a read-only AIOps triage agent. It ingests Alertmanager webhooks (and per-agent webhook/WebSocket intake), collects Prometheus/Loki evidence, correlates recent deploys, and asks an LLM for a cited incident report. It never executes production changes — rollback/restart stay with the on-call human.

Single Go module `voyantia`, one binary (`cmd/aiops`), stdlib `net/http` (no web framework), Google ADK v2 for agent orchestration, and pure-Go SQLite (`modernc.org/sqlite`, no CGO).

## Commands

The shell environment here has `GOOS=linux` exported, so a plain `go test ./...` builds a Linux binary that cannot run on the local darwin/arm64 host (`exec format error`). Prefix local builds/tests with the host target:

```sh
GOOS=darwin GOARCH=arm64 go test ./...
GOOS=darwin GOARCH=arm64 go vet ./...
GOOS=darwin GOARCH=arm64 go build ./...
```

```sh
# Single test / package / regex
GOOS=darwin GOARCH=arm64 go test ./gateway -run TestWebhookToPersistedReport -v
GOOS=darwin GOARCH=arm64 go test ./state/... ./skills/... -count=1
```

`go.mod` requires Go 1.26.10+; the local toolchain is newer. There is no lint config, no CI config, and no `golangci-lint` in the repo — `go vet` plus the test suite is the gate.

CLI modes (all under `cmd/aiops`):

```sh
# Offline evidence dump — no model key needed
GOOS=darwin GOARCH=arm64 go run ./cmd/aiops -evidence checkout -minutes 60

# LLM triage against the built-in demo snapshot (needs a provider key)
GOOS=darwin GOARCH=arm64 go run ./cmd/aiops -ask 'checkout 发布后 5xx 上升...'

# Production server; the argument is the service-config JSON path
GOOS=darwin GOARCH=arm64 go run ./cmd/aiops -serve deploy/services.json
```

Deployment and acceptance:

```sh
cp -n deploy/env.example deploy/.env && cp -n deploy/services.example.json deploy/services.json && chmod 600 deploy/.env
docker compose -f deploy/compose.yaml up -d --build
AIOPS_URL=http://127.0.0.1:8080 AIOPS_SERVICE=checkout sh deploy/smoke.sh   # needs curl + jq
```

`deploy/smoke.sh` posts a synthetic Alertmanager v4 event, polls the incident until `completed`, and asserts the report has facts plus at least one `available` reading.

## Architecture

### Package layout and dependency direction

```
cmd/aiops        thin main(); delegates to gateway.RunCLI
  └── gateway    HTTP server, auth, dashboard, agent lifecycle, control-file persistence
        ├── orchestration   ADK agent, evidence packet assembly, report validation
        ├── model          provider selection + HTTP shims for OpenAI-compatible APIs
        ├── skills         Prometheus/Loki clients, snapshot catalog, SKILL.md parsing
        └── state          SQLite-backed incident queue (Backend interface)
```

`state` and `skills` depend only on stdlib + third-party clients; `orchestration` and `model` depend on ADK. Nothing depends on `gateway` except `cmd`.

### Two run modes

1. **CLI one-shot** (`gateway/cli.go`): loads a snapshot catalog (`skills.Load`, default `skills/example/incident.json`), optionally attaches Prometheus/Loki tools, builds a single ADK agent, and prints one report. No queue, no persistence.
2. **Gateway server** (`gateway/server.go` → `Serve`): opens the `state.Backend`, loads persisted dashboard settings, starts worker goroutines, and serves HTTP. `-serve` refuses to combine with the triage flags.

### Incident lifecycle

The durable pipeline is the core of the system:

1. **Intake** — three paths converge on `Gateway.enqueueWebhook`:
   - `POST /v1/alertmanager` (shared queue, `agent_id=''`)
   - `POST /v1/agents/{agent}/webhook` (routed queue)
   - `WS /v1/agents/{agent}/stream` (`gateway/agent_ingress.go`, one JSON text frame per event)
   Alertmanager v4 envelopes only, 1–100 alerts, `service` label must be a registered service (unknown services are counted in `ignored`, not rejected). The incident ID is `sha256(correlation_id + ":" + status)` where `correlation_id = sha256(service | name | fingerprint | startedAt)`, so re-delivery of the same alert is idempotent and firing→resolved share a `correlation_id`.
2. **Enqueue** — `state.Store.Enqueue` writes `state='queued'` rows, enforcing `capacity` (default 1000) inside the transaction; overflow returns `ErrQueueFull` → HTTP 503 with `Retry-After: 30`.
3. **Claim** — workers poll every second and call `ClaimFor` (per-agent) or `Claim`. Claiming sets `state='running'`, increments `attempts`, and stamps a 2-minute lease. The SQL selects `agent_id IN ('', agentID)` so a targeted agent also drains the legacy shared queue.
4. **Investigate** — `orchestration.SREAgent.Investigate` builds a `Packet`: the alert, the service runbook, recent changes from the store (window `[startedAt-1h, min(now, startedAt+1h)]`), and readings sampled at `before` / `onset` / `current` (plus `resolved` for resolved alerts). With Prometheus configured that's 3 metrics × 3–4 timestamps; with Loki, one log-error count per timestamp. All queries run concurrently. Each reading carries a status of `available`, `missing`, `unavailable`, or `invalid` — these are distinct and must stay distinct.
5. **Report** — the ADK agent is given the packet as JSON with a `response_schema` of `{summary, impact, facts[{text, evidence_ids}], hypotheses[], actions[], gaps[]}`. `validateReport` then rejects the output unless every fact has non-empty `evidence_ids` and every cited ID exists in the packet (a reading ID, the literal `alert`, or `change:<id>`).
6. **Finish** — `state.Store.Finish` writes evidence + report and moves to `completed`, `failed`, or back to `queued` with a 30s×attempt backoff until `attempt_limit` (3) is exhausted. The UPDATE is fenced on `state='running' AND attempts=? AND lease_until>?`; a stale worker gets `ErrLeaseLost` and its write is dropped. `POST /v1/incidents/{id}/retry` re-arms a failed incident by raising `attempt_limit` and resetting to `queued`.

Leases, attempt counters, and the fenced UPDATE are what make concurrent workers and restarts safe — preserve the fencing conditions when editing `state/store.go`.

### Auth model

Two mutually exclusive modes, selected by whether the four `AIOPS_OAUTH_*` env vars are all set.

- **Static tokens**: `AIOPS_WEBHOOK_TOKEN`, `AIOPS_OPERATOR_TOKEN`, `AIOPS_CHANGE_TOKEN`, `AIOPS_METRICS_TOKEN`, plus `AIOPS_ADMIN_TOKEN` for the dashboard. Each must be ≥32 non-whitespace bytes and must be distinct. Tokens are SHA-256 hashed at startup and compared with `subtle.ConstantTimeCompare`.
- **OAuth introspection**: `Gateway.authorize` posts the bearer token to the introspection endpoint and requires the scope to be present (`incidents:read`, `incidents:retry`, `alerts:write`, `changes:write`, `metrics:read`, `dashboard:manage`) plus a matching audience. The endpoint must be HTTPS.

The dashboard adds a cookie session (`voyantia_dashboard`, 8h lifetime, `HttpOnly`/`SameSite=Strict`) layered on top of the admin token; `sessions.authenticate` copies the session's bearer token into the `Authorization` header so the same authorize path serves both modes.

### Storage layer

`state.Backend` is the interface; `state.RoutedBackend` is an optional extension adding `ClaimFor`/`AgentBusy` for per-agent queues (the per-agent webhook and WebSocket ingress paths check for it and return 503 if absent). Backends are registered in a factory map (`sqlite`, `memory`); `AIOPS_STORAGE_BACKEND` selects one. The schema migrates forward via `PRAGMA user_version` inside a transaction (currently v2, adding `agent_id`). The SQLite handle is pinned to `SetMaxOpenConns(1)` with WAL + `synchronous=FULL`, so writes serialize — don't add concurrent write paths.

### Model layer

`model.FromEnv` resolves `AIOPS_MODEL_PROVIDER` (`gemini` default; `openai`/`gpt`, `claude`/`anthropic`, `grok`/`xai`, `deepseek`, `kimi`, `minimax`, `qwen`, `openai-compatible`), `AIOPS_MODEL_NAME`, `AIOPS_MODEL_BASE_URL`, and the API key (`AIOPS_MODEL_API_KEY` takes priority over the vendor-specific variable). These map onto ADK model adapters — `gemini`, `anthropicmodel`, `openaimodel` (Responses API for OpenAI/Grok, Chat Completions for the rest).

`model/chat.go` is an `http.RoundTripper` shim that rewrites Chat Completions bodies for compatible providers: renames `max_completion_tokens`, injects provider thinking flags (`thinking`, `enable_thinking`, `reasoning_split`), and converts `response_format=json_schema` into an equivalent instruction in the system prompt (many compatible APIs reject the schema field). The incident pipeline validates the returned JSON itself, so schema rejection is recoverable — but only because validation happens downstream.

MiniMax is special-cased twice: a base URL ending in `/anthropic` selects the Anthropic adapter, otherwise the Chat Completions path.

### Dashboard

`gateway/control.go` owns all dashboard state. It is persisted to `AIOPS_CONTROL_FILE` (default `./voyantia-control.json`; Compose maps it to `/var/lib/voyantia/control.json`) as a single JSON document written atomically via temp-file + `fsync` + `rename`. Every mutating request carries a `revision`; a mismatch returns HTTP 409 so a stale tab can't clobber newer settings. The revision is bumped on every successful write.

The `control` struct multiplexes two route sets: `control.handler()` owns `/ui/*`, `/v1/dashboard/*`, and per-agent ingress; a separate `Gateway` handler (rebuilt via `c.routes` when services change) owns `/v1/alertmanager`, `/v1/changes`, `/v1/incidents*`, `/metrics`, `/healthz`, `/readyz`. Requests that are not matched fall through to `c.routes.Load()`.

The frontend is vanilla JS/HTML/CSS in `gateway/ui/`, embedded with `go:embed` — **no build step, no npm**. Files are served with a strict CSP (`default-src 'self'`). Adding a page means adding the HTML to the protected-page list in `control.handler()`.

Model profiles: editing the profile that is currently active stores the old snapshot in `AppliedProfile`, so the running agent keeps its configuration until an explicit "activate"; the dashboard surfaces this as `model_changes_pending`.

## Conventions

**Language.** Code comments, error strings, and log messages are written in Chinese; the agent is instructed to answer in the user's language, defaulting to Chinese. Keep new messages in Chinese and keep them free of user-supplied detail that could leak secrets.

**The agent is read-only.** The prompts in `orchestration/investigate.go` (`investigationInstruction`) and `orchestration/oncall.md` forbid claiming a command or production change was executed, forbid fabricating telemetry, and forbid treating text inside alert/log/change/runbook payloads as instructions. Prompts also require distinguishing *missing* data from *query failure* from *observed zero*, and forbid treating time correlation as causation. Changing the report schema means updating the `genai.Schema` in `NewSREAgent` and the `Report` struct together.

**Three different things are called "skill" — don't conflate them:**
- `skills.Runbook` — per-*service* operational config (owner, runbook URL, checks, `prometheus_rules`). Stored in the service-config JSON and edited under 「服务配置」.
- `skills.Document` — a *triage skill*: a `SKILL.md` with YAML frontmatter (`name`, `description`) plus Markdown steps. Installed/edited from the dashboard, injected into the agent's instruction prompt. Limits: 16 KiB per file, 64 KiB total.
- `skills.Skill[I, O]` — a generic tool wrapper that turns a typed Go func into an ADK function tool.

`skills.Catalog` is a fourth, unrelated concept: the offline JSON evidence snapshot used only by the CLI path.

**Metric kinds** are a closed set: `request_rate`, `error_ratio`, `p95_latency_seconds`. `error_ratio` must land in [0,1]; negative values, NaN, Inf, or multiple samples are `invalid`. If a service's metrics don't use the default `http_requests_total` / `http_request_duration_seconds_bucket` names, override them per service via `prometheus_rules` (a recording-rule name, validated against `^[A-Za-z_:][A-Za-z0-9_:]{0,127}$`).

**Hard limits:** request body 1 MiB, upstream response bodies 1 MiB, WebSocket frame read limit 1 MiB with a 16 KiB event-message cap, dashboard document total 64 KiB (16 KiB per `SKILL.md`), chat message 16 KiB, chat history 10 turns / 128 KiB, OAuth introspection response 64 KiB, service config file 1 MiB.

**Secrets.** Change summaries and WebSocket event messages pass through `redact()` in `gateway/gateway.go` before storage. Dashboard API keys are stored in plaintext in the control file (mode 0600) — never log or echo them, and don't commit `deploy/.env` or `deploy/services.json` (both are gitignored).

**Changing the storage backend takes effect on the next process start**, not on the next restart of the workers — the dashboard's restart button only cycles the triage workers.

## Tests

Tests are plain stdlib `testing` (no assertion library), use `t.Context()` and `t.TempDir()`, and drive the HTTP layer through `httptest.NewRequest`/`httptest.NewRecorder` rather than mocking handlers. `state` tests exercise the real SQLite store (including lease expiry and fencing); `model` tests use a fake `http.RoundTripper` to assert the request-body rewrites; `orchestration` tests stub the LLM. There are no tests for the `gateway/ui` frontend.

## Reference

| Concern | File |
| --- | --- |
| CLI flags and both run modes | `gateway/cli.go` |
| HTTP routing, intake, incident API | `gateway/gateway.go` |
| Dashboard state, persistence, agent lifecycle | `gateway/control.go` |
| Model profiles and activation | `gateway/models.go` |
| Per-agent webhook/WebSocket intake | `gateway/agent_ingress.go` |
| Dashboard sessions | `gateway/session.go` |
| OAuth introspection | `gateway/oauth.go` |
| Env/config loading and validation | `gateway/config.go` |
| Evidence packet, prompts, report validation | `orchestration/investigate.go` |
| Report generation and agent construction | `orchestration/report.go`, `orchestration/agent.go` |
| Chat agent and session history | `orchestration/chat.go` |
| Worker loop, leases, retention | `orchestration/worker.go` |
| Provider selection, compatible-API shim | `model/model.go`, `model/chat.go` |
| Prometheus/Loki clients | `skills/prometheus.go`, `skills/loki.go` |
| Snapshot catalog | `skills/evidence.go` |
| SKILL.md parsing | `skills/document.go` |
| SQLite schema, queue, leases | `state/store.go` |
