# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Voyantia is an AIOps incident agent with two modes that share one binary, one database, and one event ingress:

1. **Read-only triage** (always on). Ingests alerts, collects Prometheus/Loki evidence, correlates recent deploys, and asks an LLM for a cited incident report. It never executes production changes — rollback/restart stay with the on-call human.
2. **Closed-loop remediation** (opt-in via `AIOPS_AX_CONFIG`). Promotes an event into a durable, tenant-scoped task that runs with a configured local, Docker or Kubernetes executor, proposes a remediation plan, waits for a recorded human approval, then the *control plane* (not the model) applies a fenced patch and verifies recovery.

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

# AX roles — normally run as containers, not by hand
GOOS=darwin GOARCH=arm64 go run ./cmd/aiops -ax-runtime   # sandbox workload, one task
GOOS=darwin GOARCH=arm64 go run ./cmd/aiops -ax-tools     # MCP sidecar on 127.0.0.1:8091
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
cmd/aiops              thin main(); dispatches the four roles (-ask/-evidence, -serve, -ax-runtime, -ax-tools)
  └── gateway          HTTP server, auth, dashboard, agent lifecycle, event routing, AX wiring
        ├── assistant                dashboard assistant: operation catalog, proposals (gateway/assistant.go)
        ├── orchestration            ADK agent, evidence packet, report validation
        │     ├── closedloop         AX control plane + sandbox runtime (task state machine)
        │     └── workflow           workflow v2 graph compiler, runner, canvas layout, A2A peers
        ├── model                   provider selection + HTTP shims for OpenAI-compatible APIs
        ├── skills                  Prometheus/Loki clients, snapshot catalog, SKILL.md parsing, MCP surface
        └── state                   SQLite incident queue + task store (Backend / TaskBackend)
```

`state` and `skills` depend only on stdlib + third-party clients; `orchestration` and `model` depend on ADK. Nothing depends on `gateway` except `cmd`.

### Event ingress — one router, four dialects

All intake funnels through `gateway/event_router.go`. `gatewayWebhook` (`event_router.go:118`) reads the raw body once and **content-sniffs** the format:

| Dialect | Detected by | Handler |
| --- | --- | --- |
| Alertmanager v4 | non-empty `version` field | `enqueueAlertmanager` → legacy `Gateway.enqueueWebhook` |
| PagerDuty v3 | non-empty `event` object | `gateway/pagerduty.go` |
| Generic gateway event | neither | `acceptGatewayEvent` |

Plus two custom-service dialects in `gateway/service_webhook.go`: **sync** (`POST /v1/agents/{agent}/webhook/{service}` → returns the model's reply inline, 200) and **async** (`POST /v1/gateway/services/{agent}/{service}` → enqueues a `message`-type event, 202).

Routes (`gateway/control.go:232-238`):

```
POST /v1/alertmanager                        POST /v1/gateway/webhook     → alerts:write
GET  /v1/agents/{agent}/stream                GET  /v1/gateway/stream      → alerts:write (WS)
POST /v1/agents/{agent}/webhook               POST /v1/agents/{agent}/webhook/{service}   → per-service token
POST /v1/gateway/services/{agent}/{service}                                         → per-service token
POST /v1/ax/runtime/{id}/{op}  POST /v1/ax/approvals  POST /v1/ax/approvals/feishu     → AX internal
```

**`/v1/alertmanager` is no longer Alertmanager-only** — it points at the same sniffing handler, so a PagerDuty payload posted there also works. The old `Gateway.alerts` handler survives only because `NewGateway` is still used standalone and as the `guard` inside `control.handler()`.

Normalization contract (`gatewayEvent`, `event_router.go:22-33`): `{id, type, source, agent_id, service, name, message, time, at, payload}` with `type ∈ {alert, message}`. Legacy WS frames are coerced to `source=stream, type=alert`. **The same event posted over HTTP and WS produces the same incident ID and the same owning Agent** — don't break that equivalence.

Event identity: `ID = CorrelationID = sha256(identity parts joined by \x00)`, where identity is `event|source|type|target|service|upstreamID` (or `stream|target|service|id` for legacy frames). `status` is `firing` for alerts, `received` for messages. `redact()` is applied to the message.

**Agent assignment** (`routeBatch`, `event_router.go:195-253`): an explicit `agent_id` (path segment or query param) is validated by `checkIngressTarget` — unknown agent → 404, protocol disabled → 403, backend without `RoutedBackend` → 503. Otherwise the event is assigned to a **randomly chosen running agent** with that protocol enabled; if the pool is empty it falls back to `store.Get(job.ID)` so a replayed event keeps its original owner, else 503 with `Retry-After: 30`. An `alert`-type event whose `service` is unregistered → 400.

### Read-only triage lifecycle

1. **Enqueue** — `state.Store.Enqueue` writes `state='queued'` rows, enforcing `capacity` (default 1000) inside the transaction; overflow → `ErrQueueFull` → HTTP 503 with `Retry-After: 30`.
2. **Claim** — workers poll every second and call `ClaimFor` (per-agent) or `Claim`. Claiming sets `state='running'`, increments `attempts`, stamps a 2-minute lease. The SQL selects `agent_id IN ('', agentID)` so a targeted agent also drains the legacy shared queue.
3. **Investigate** — `orchestration.SREAgent.Investigate` builds a `Packet`: the alert, the service runbook, recent changes from the store (window `[startedAt-1h, min(now, startedAt+1h)]`), and readings sampled at `before` / `onset` / `current` (plus `resolved`). With Prometheus configured that's 3 metrics × 3–4 timestamps; with Loki, one log-error count per timestamp. All queries run concurrently. Each reading carries a status of `available`, `missing`, `unavailable`, or `invalid` — these are distinct and must stay distinct.
4. **Report** — the ADK agent gets the packet as JSON with a `response_schema` of `{summary, impact, facts[{text, evidence_ids}], hypotheses[], actions[], gaps[]}`. `validateReport` rejects the output unless every fact has non-empty `evidence_ids` and every cited ID exists in the packet (a reading ID, the literal `alert`, or `change:<id>`).
5. **Finish** — `store.Finish` writes evidence + report and moves to `completed`, `failed`, or back to `queued` with a 30s×attempt backoff until `attempt_limit` (3). The UPDATE is fenced on `state='running' AND attempts=? AND lease_until>?`; a stale worker gets `ErrLeaseLost` and its write is dropped. `POST /v1/incidents/{id}/retry` re-arms a failed incident.

### Workflow subsystem

A **workflow** is a user-authored DAG that chains several read-only agent calls into one run. It is the third execution path alongside triage and AX, and it is *not* a remediation path: workflow nodes use the same read-only tool surface as the triage agent (`orchestration/chat.go` → `newReadOnlyConfig`), so a workflow can observe and report but never change production.

- **Definition** — `orchestration/workflow/graph.go` defines the v2 contract: nodes carry an output signature (`string`, `number`, `boolean`, `object`, `array`), edges carry a field-level transform, and `Compile` rejects duplicate edges, unknown ports, type mismatches and DAG cycles. `docs/workflow-v2.schema.json` is the published schema; `docs/workflow-v2.example.json` is a runnable example.
- **Execution** — `orchestration/workflow/run.go` runs a compiled graph: a node fires only once *all* of its upstream inputs are ready, fan-in joins multiple upstream outputs into one input (strings joined by a blank line, arrays concatenated), and a node whose branch was not taken is marked `skipped` rather than failed. `fixed_loop.go` implements the two loop shapes: fixed rounds with parallel members, and condition-driven re-check.
- **Remote targets** — `orchestration/workflow/peer.go` calls A2A 1.0 `message:send` endpoints registered in `AIOPS_A2A_PEERS` (`{"alias":{"url":"https://…","token_env":"…"}}`). The gateway appends `/message:send`; the peer must return a JSON object matching the node's output signature. Clients cannot name a destination — only an alias that the operator registered.
- **Persistence** — definitions live in the control document (`controlSettings.Workflows`); each run is a row in `workflow_tasks` (`state/workflow_task.go`) holding the submitted definition snapshot, the inputs and the per-node results. A run survives a dashboard refresh, and each gateway runs at most 4 concurrent workflows.
- **The editor** — `frontend/workflow/` is a React Flow canvas. Its build output `gateway/ui/workflow-dist/` is `go:embed`-ed, so source and bundle must be committed together.

### AX closed-loop lifecycle (opt-in)

Enabled only when `AIOPS_AX_CONFIG` points at an AX JSON config; otherwise every legacy path behaves exactly as before.

A **task** = one event promoted into a durable, tenant-scoped, resumable unit of work with a per-task workspace. The executor in `orchestration/closedloop/executor.go` owns instance lifecycle and authentication. The release target independently supplies Observe and Restore for Kubernetes or an HTTP release service. Two separate state machines:

- **Task phases**: `queued → provisioning → diagnosing → planning → waiting_approval → executing → verifying → reporting → closed`
- **Sandbox states**: `pending, starting, running, suspending, suspended, resuming, terminating, terminated, retained, lost, awaiting_archive`

`closedloop.Control` (`orchestration/closedloop/control.go:85`) runs a **1 Hz reconcile loop** over tasks whose `due` has arrived (up to 32 per tick, 15 s step budget each). The flow:

1. `queued` — waits for the assigned Agent to be `Running`, then `ReserveTask` enforces the instance quota (`max_concurrent` or legacy `max_pods`).
2. `provisioning` — The local executor starts a trusted in-process worker; Docker creates a container on a dedicated internal network. For Kubernetes, `Kubernetes.Ensure` creates the PVC (`ReadWriteOncePod`, 1 GiB) and a 2-container Pod (`runtime` + `tools` sidecar). **Network isolation is a hard precondition**: `checkIsolation` (`kubernetes.go:227`) requires *exactly one* NetworkPolicy named `voyantia-isolation` in the task namespace, with an empty podSelector, **zero** ingress rules, and exactly 2 egress rules (control :8080, kube-dns :53). Anything else → provisioning is refused. It is fail-closed.
3. `diagnosing` — the sandbox runs the ADK workflow; the `metrics`/`logs`/`deployment`/`changes` branches run in parallel.
4. `planning` — the sandbox calls the AX `plan` op; the model proposes a `Plan`.
5. `waiting_approval` — `Control.checkpoint` (`control.go:289`) re-derives the trusted evidence **from the store** and byte-compares it against what the sandbox submitted (`bytes.Equal`); a mismatch is `ErrConflict`. It then persists the plan digest, creates a `state.Approval`, and enqueues an `approval` delivery intent. The executor removes the worker and keeps the workspace.
6. **Suspend/resume** — on approval, `Generation++` and the next worker opens the same workspace.
7. `executing` — `Control.execute` (`control.go:471`) applies a **fenced JSON Patch** to a Kubernetes target (the HTTP release driver uses a strong ETag, If-Match and an action ID): `test` ops on `/metadata/uid`, `/metadata/resourceVersion`, container name and image, then `replace` the image and `add` the annotation `voyantia.io/action: <approval-id>`.
8. `verifying` — `Control.verify` samples metrics + deployment readiness; the `LoopAgent` repeats until `MaxRounds`.
9. `reporting` — `buildReport` → durable `Report` + `ReportDigest`; `im`/`jira`/`confluence` delivery intents are enqueued in the **same transaction** as the phase change.
10. `closed` — Pod removed; the PVC is removed only after jira/confluence delivery receipts arrive.

**Ambiguous writes are treated as "might have happened."** The PATCH error is deliberately ignored (`_ = c.Kube.request(...)`), then `recoverAction` (`control.go:438`) reads the Deployment back and decides `confirmed` (→ `verifying`) or `unknown` (→ `reporting`, human handoff). It never blindly retries.

### The AX safety model

- **The model cannot write.** The sandbox proposes a plan; the *control plane* executes it, only after a recorded human approval. The MCP tool surface (`skills/task_mcp.go`) has no "write to production" primitive — `execute` is a *request*, and the control plane independently re-verifies the digest, rule, config revision, approver list, expiry, and target UID/resourceVersion/image before patching.
- **`eligible()`** (`control.go:282`) — remediation is allowed only if the event is a `firing` alert (not a `message`), the rule has a `restore_image`, the deployment UID/version/image are known, the current image differs from the restore image, and the *current* metric window shows `error_ratio > max_error` and `request_rate >= min_request_rate`.
- **The plan digest is the approval token.** `state.Approval{ID: Digest(taskID+planBytes), Digest: Digest(planBytes)}` (`control.go:363`); the `execute` op re-checks it plus the rule, revision, approver list, and expiry.
- **Clients never supply destinations, Kubernetes paths, or headers** (`api.go:49`). The model cannot name a target.
- **Pod identity is verified with a Kubernetes `TokenReview`** against audience `voyantia-ax`, requiring the `authentication.kubernetes.io/pod-uid` extra to equal the recorded `t.InstanceID` and the username to be `system:serviceaccount:<namespace>:voyantia-sandbox` (`kubernetes.go:193`).
- **The sandbox never holds the model key.** It asks the control plane for `generate`; the control plane resolves the frozen model profile and calls `model.NewRestricted(ctx, p, c.ax.Config.ModelHosts)` — a `RoundTripper` that only allows HTTPS requests whose Host is in `model_hosts` (`model/model.go:133`).
- **Pod deletion is UID-fenced.** `Remove` (`kubernetes.go:167`) passes the observed UID as a delete precondition and refuses if `t.InstanceID` doesn't match — it never deletes a pod it didn't create. `owns()` refuses any resource whose labels don't match.

### AX runtime API and identity

All workers use the task-scoped runtime API and a generation-bound identity. Kubernetes workers use a projected token verified through TokenReview. Docker workers use TLS, an ephemeral token and an inspected running container ID. Local workers share the trusted controller process and call its private loopback listener. Docker and local use an embedded MCP server with the same tools as the Kubernetes sidecar.

Ops and the phases they are allowed in (`api.go:87-185`):

| op | allowed phase | effect |
| --- | --- | --- |
| `context` | any | `{task, event, snapshot}` |
| `metrics` / `logs` / `deployment` / `changes` | diagnosing, planning, verifying | read-only observations (persisted outside `verifying`) |
| `generate` | planning, reporting | model inference, capped at `ModelCalls >= 2` → 409 |
| `plan` | diagnosing | flips phase to `planning` |
| `checkpoint` | planning | `{checkpoint, digest}`; digest verified → `Control.checkpoint` |
| `execute` | executing | `{digest}` must equal `t.Digest` → `Control.execute` |
| `draft-report` / `report` | reporting | digest must equal `Digest(draft.Markdown)` → `Control.close` |
| `verify` | verifying | one verification round |

Approval callbacks (external → control plane): `POST /v1/ax/approvals` (generic HMAC-SHA256 adapter; signature over `"<X-AX-Timestamp>." + raw body`, skew window [-300 s, +30 s]) and `POST /v1/ax/approvals/feishu` (native Feishu card callback — requires an encrypted envelope, verifies `X-Lark-Signature` + timestamp + nonce + verification token, and checks the acting operator's `open_id` is an authenticated approver).

### MCP tool surface

`skills/task_mcp.go` is the only place the sandbox's tool surface is defined: six tools (`metrics`, `logs`, `deployment`, `changes`, `execute`, `verify`), served over stateless streamable HTTP at `127.0.0.1:8091/mcp` by the `-ax-tools` sidecar. The sidecar proxies every call to the control plane (`transport.go:71`); the `-ax-runtime` container is the MCP *client*. This is separate from the pre-existing ADK `functiontool` surface in `skills/tools.go` used by the legacy triage agent.

### Delivery outbox

`closedloop/delivery.go:83` runs a 1 Hz outbox worker that claims one delivery at a time. It PUTs to `{channel.url}/{sha256(delivery.key)}` with `Idempotency-Key` and `Authorization: Bearer $TOKEN_ENV`, expecting 2xx + `{"id": "<external id>"}`. Native drivers exist for `feishu`, `jira`, and `confluence`; `createExternal` (`connectors.go:132`) handles the "POST is not idempotent" problem by marking `create_pending` on an ambiguous response and only ever retrying the *search*. `Config.DestinationVersions()` hashes each channel config so a delivery is refused if the channel config changed since the intent was created.

Delivery states: `pending → sending → delivered`, or `needs_operator` after 8 failed attempts; the dashboard can re-arm those.

### Tenant model

One tenant per control plane and per database. `state.Store.BindTenant` creates `ax_owner(id=1, tenant)` and refuses to start if the DB already belongs to a different tenant. When AX is on, the gateway **re-hashes the incident and correlation IDs with the tenant** (`Digest(tenant + "\x00" + id)`, `event_router.go:213`) — so the same upstream event yields different IDs in AX vs non-AX mode, and IDs cannot collide across tenants. There are no per-tenant namespaces; tenants get separate control planes.

### Auth model

Two mutually exclusive modes, selected by whether the four `AIOPS_OAUTH_*` env vars are all set.

- **Static tokens**: `AIOPS_WEBHOOK_TOKEN`, `AIOPS_OPERATOR_TOKEN`, `AIOPS_CHANGE_TOKEN`, `AIOPS_METRICS_TOKEN`, plus `AIOPS_ADMIN_TOKEN` for the dashboard. Each must be ≥32 non-whitespace bytes and must be distinct. Tokens are SHA-256 hashed at startup and compared with `subtle.ConstantTimeCompare`.
- **OAuth introspection**: `Gateway.authorize` posts the bearer token to the introspection endpoint and requires the scope to be present (`incidents:read`, `incidents:retry`, `alerts:write`, `changes:write`, `metrics:read`, `dashboard:manage`) plus a matching audience. The endpoint must be HTTPS.

**Per-service webhook tokens** (`gateway/service_webhook.go`) are a third, narrower scheme: a 32–256 byte bearer token stored **only as a SHA-256 hash** in the control file; the raw token is never returned by the dashboard (`publicHooks`).

The dashboard adds a cookie session (`voyantia_dashboard`, 8h lifetime, `HttpOnly`/`SameSite=Strict`) layered on top of the admin token; `sessions.authenticate` copies the session's bearer token into the `Authorization` header so the same authorize path serves both modes.

### Storage layer

`state.Backend` is the incident-queue interface; `state.RoutedBackend` adds `ClaimFor`/`AgentBusy` for per-agent queues; `state.TaskBackend` (`state/task.go:82`) adds the AX task operations. The gateway type-asserts for these and returns 503 when the backend doesn't support them (the `memory` backend is rejected outright for AX).

Backends are registered in a factory map (`sqlite`, `memory`); `AIOPS_STORAGE_BACKEND` selects one. The schema migrates forward via `PRAGMA user_version` inside a transaction — **currently at v5**:

| version | contents |
| --- | --- |
| v0 | `incidents`, `changes` tables + indexes |
| v1 | `incidents.agent_id` column + index |
| v2 | `taskSchema` → `ax_tasks`, `ax_deliveries` (`user_version=3`) |
| v3 | `taskHistorySchema` → `ax_history`, `ax_observations` (`user_version=4`) |
| v4 | `workflowTaskSchema` → `workflow_tasks` (`user_version=5`) |

`ax_owner` is created lazily by `BindTenant` and is deliberately *not* version-gated.

Key design points:

- **`ax_tasks` is a document table.** The whole `state.Task` is JSON in `document`; the only real columns are `version` and `due`. `version` **is** the lease — `saveTask` does `UPDATE ... SET version=version+1 WHERE id=? AND version=?` and returns `ErrLeaseLost` when `RowsAffected() != 1`. There are no `attempts`/`lease_until` columns; AX tasks have no retry budget, they have a `Deadline`. `due` is the scheduler timer in Unix ms, with `due = -1` meaning "parked, no scheduled wakeup".
- **`ax_tasks.id` is a 1:1 FK to `incidents.id`** (`ON DELETE CASCADE`). One event = one `incidents` row + one `ax_tasks` row, inserted in the **same transaction**. The `incidents` table remains the queue.
- **The legacy workers must not steal AX work.** `ClaimFor` adds `AND NOT EXISTS(SELECT 1 FROM ax_tasks WHERE ax_tasks.id=incidents.id)` to both the lease-expiry sweep and the claim selection. Don't remove that predicate.
- **`incidents.state` becomes a projection of the task phase** — `queued` → `"queued"`, anything else → `"running"`, `closed` → `"completed"`. `evidence` and `report` are copied from the task document so `GET /v1/incidents/{id}` still works.
- **`Prune` skips** incidents whose AX task is still scheduled (`due>=0`), retained (`sandbox='retained'`), or has undelivered outbound deliveries.
- **The outbox is transactional** — delivery intents are inserted in the same commit as the phase change, keyed `taskID + "/v1/" + channel` (or `approvalID + "/approval"`), with `ON CONFLICT(key) DO NOTHING` for idempotency.
- The SQLite handle is pinned to `SetMaxOpenConns(1)` with WAL + `synchronous=FULL`, so writes serialize — don't add concurrent write paths.

### Model layer

`model.FromEnv` resolves `AIOPS_MODEL_PROVIDER` (`gemini` default; `openai`/`gpt`, `claude`/`anthropic`, `grok`/`xai`, `deepseek`, `kimi`, `minimax`, `qwen`, `openai-compatible`), `AIOPS_MODEL_NAME`, `AIOPS_MODEL_BASE_URL`, and the API key (`AIOPS_MODEL_API_KEY` takes priority over the vendor-specific variable). These map onto ADK model adapters — `gemini`, `anthropicmodel`, `openaimodel` (Responses API for OpenAI/Grok, Chat Completions for the rest).

`model/chat.go` is an `http.RoundTripper` shim that rewrites Chat Completions bodies for compatible providers: renames `max_completion_tokens`, injects provider thinking flags (`thinking`, `enable_thinking`, `reasoning_split`), and converts `response_format=json_schema` into an equivalent instruction in the system prompt (many compatible APIs reject the schema field). The incident pipeline validates the returned JSON itself, so schema rejection is recoverable — but only because validation happens downstream.

`model.NewRestricted` is the AX variant: it only permits HTTPS requests to hosts in the configured `model_hosts` allowlist.

MiniMax is special-cased twice: a base URL ending in `/anthropic` selects the Anthropic adapter, otherwise the Chat Completions path.

### Dashboard

`gateway/control.go` owns all dashboard state. It is persisted to `AIOPS_CONTROL_FILE` (default `./voyantia-control.json`; Compose maps it to `/var/lib/voyantia/control.json`) as a single JSON document written atomically via temp-file + `fsync` + `rename`. Every mutating request carries a `revision`; a mismatch returns HTTP 409 so a stale tab can't clobber newer settings. The revision is bumped on every successful write.

The `control` struct multiplexes two route sets: `control.handler()` owns `/ui/*`, `/v1/dashboard/*`, `/v1/ax/*`, and the new ingress routes; a separate `Gateway` handler (rebuilt via `c.routes` when services change) owns `/v1/alertmanager`, `/v1/changes`, `/v1/incidents*`, `/metrics`, `/healthz`, `/readyz`. Requests that are not matched fall through to `c.routes.Load()`.

The dashboard frontend is vanilla JS/HTML/CSS in `gateway/ui/`, embedded with `go:embed`. Files are served with a strict CSP (`default-src 'self'`). Adding a page means adding the HTML to the protected-page list in `control.handler()`.

The **workflow editor** is the one exception: it is a React + React Flow app in `frontend/workflow/` (TypeScript, esbuild, Dagre). `npm run build` regenerates `gateway/ui/workflow-dist/`, which is `go:embed`-ed and therefore **must be committed** alongside the source. `node_modules/` is gitignored; `package-lock.json` is committed so the bundle is reproducible.

Model profiles: editing the profile that is currently active stores the old snapshot in `AppliedProfile`, so the running agent keeps its configuration until an explicit "activate"; the dashboard surfaces this as `model_changes_pending`.

### 系统 AI 助手

A fourth execution path alongside triage, AX and workflows: the operator drives the control plane in natural language from a chat page. It is a *proposal* path, not a write path.

- **Entry** — every dashboard page renders a fixed robot button (`.assistant-launcher` in `gateway/ui/theme.css`) linking to `/ui/assistant.html`. That page is in the protected-page list in `control.handler()`, and `gateway/ui/login.js` carries `assistant` in its `next` allowlist.
- **Route** — `POST /v1/dashboard/assistant/chat`, scope `dashboard:manage`, 120 s write deadline, at most 4 concurrent sessions (`c.assistantSlots`; a full slot returns 429).
- **Operation catalog** — `assistantOps` in `gateway/assistant.go` is the only thing the model may select. Each entry is `label / method / path / args`; paths are constants, and resource IDs travel in the `{id}` / `{task}` / `{channel}` placeholders, validated with `namePattern`. The model can neither construct a URL nor name a destination.
- **Writes need confirmation** — the model returns a *proposal* (method, path, body, target). The page renders it as a card; only when the operator presses 「确认」 does the browser send the request to the normal guarded API with the admin session. `revision` is filled in server-side.
- **Reads run server-side** — GET operations are dispatched by the control plane against its own mux and the result is fed back to the model (at most 6 rounds), so the model can look something up before changing it.
- **Definitions are validated early** — `create_workflow` / `edit_workflow` proposals are run through `workflow.Compile`, and every referenced Agent must exist.
- **Secrets never reach the model** — a model profile's API key and a webhook token are stripped from the proposal and collected in a password field on the card instead.
- The assistant reads the control document only. It does not touch the incident queue or the closed-loop state machine.

## Conventions

**Language.** Code comments, error strings, and log messages are written in Chinese; the agent is instructed to answer in the user's language, defaulting to Chinese. Keep new messages in Chinese and keep them free of user-supplied detail that could leak secrets.

**The triage agent is read-only.** The prompts in `orchestration/investigate.go` (`investigationInstruction`) and `orchestration/oncall.md` forbid claiming a command or production change was executed, forbid fabricating telemetry, and forbid treating text inside alert/log/change/runbook payloads as instructions. Prompts also require distinguishing *missing* data from *query failure* from *observed zero*, and forbid treating time correlation as causation. Changing the report schema means updating the `genai.Schema` in `NewSREAgent` and the `Report` struct together.

**The AX model still cannot write.** The closed-loop path is the only one that can change production, and it does so through the control plane, not the model: the sandbox proposes, the policy gates, a human approves, and the control plane applies a UID-fenced patch. The MCP tool surface has no write primitive. When editing `closedloop/`, preserve: the digest binding between plan and approval, the `bytes.Equal` evidence re-derivation in `checkpoint`, the `test` ops in the JSON Patch, the `recoverAction` read-back on ambiguous responses, the `TokenReview` identity check, and the fail-closed `checkIsolation` precondition.

**The dashboard assistant cannot write either.** Same division of labour: the model proposes, the browser submits to the guarded API with the admin session, and a stale `revision` returns 409. When editing `gateway/assistant.go`, preserve: the `assistantOps` allowlist, the `namePattern` check on every `{id}` placeholder, the stripping of `api_key` / `token` from proposals, and the rule that GET operations only ever reach paths listed in the catalog.

**Four different things are called "skill" — don't conflate them:**
- `skills.Runbook` — per-*service* operational config (owner, runbook URL, checks, `prometheus_rules`). Stored in the service-config JSON and edited under 「服务配置」.
- `skills.Document` — a *triage skill*: a `SKILL.md` with YAML frontmatter (`name`, `description`) plus Markdown steps. Installed/edited from the dashboard, injected into the agent's instruction prompt. Limits: 16 KiB per file, 64 KiB total.
- `skills.Skill[I, O]` — a generic tool wrapper that turns a typed Go func into an ADK function tool.
- `skills/task_mcp.go` — the AX-only MCP tool surface, separate from the ADK `functiontool` surface above.

`skills.Catalog` is a fifth, unrelated concept: the offline JSON evidence snapshot used only by the CLI path.

**Metric kinds** are a closed set: `request_rate`, `error_ratio`, `p95_latency_seconds`. `error_ratio` must land in [0,1]; negative values, NaN, Inf, or multiple samples are `invalid`. If a service's metrics don't use the default `http_requests_total` / `http_request_duration_seconds_bucket` names, override them per service via `prometheus_rules` (a recording-rule name, validated against `^[A-Za-z_:][A-Za-z0-9_:]{0,127}$`).

**Hard limits:** request body 1 MiB, upstream response bodies 1 MiB, WebSocket frame read limit 1 MiB with a 16 KiB event-message cap, dashboard document total 64 KiB (16 KiB per `SKILL.md`), chat message 16 KiB, chat history 10 turns / 128 KiB, OAuth introspection response 64 KiB, service config file 1 MiB, rendered webhook template 64 KiB, `allow_prompt` override 8192 bytes.

**Secrets.** Change summaries, WebSocket event messages, and service-webhook payloads pass through `redact()` in `gateway/gateway.go` before storage. Dashboard API keys and per-service webhook token hashes are stored in the control file (mode 0600) — never log or echo them, and don't commit `deploy/.env`, `deploy/services.json`, or `voyantia-control.json` (all gitignored).

**Changing the storage backend takes effect on the next process start**, not on the next restart of the workers — the dashboard's restart button only cycles the triage workers.

## Configuration

`AIOPS_AX_CONFIG` is the single switch that turns the closed-loop subsystem on. Everything else for it lives in that JSON file (`deploy/ax/ax.example.json` is the template):

| key | notes |
| --- | --- |
| `tenant` | DNS-label; one tenant per database |
| `namespace` / `control_namespace` | task namespace / control namespace |
| `image` | **must be digest-pinned** `…@sha256:<64 hex>` |
| `control_url` | **HTTPS only**, no userinfo/query/fragment |
| `ca_config_map` | ConfigMap holding `ca.crt` |
| `max_pods` | 1..100 — concurrent sandbox quota |
| `timeout_minutes` | 1..10080 — the task's total deadline |
| `model_hosts` | allowlist of model authorities, enforced at the `RoundTripper` level |
| `rules` | per-service remediation policy (`restore_image`, `min_request_rate`, `max_error_ratio`, `interval_seconds`, `healthy_windows`, `max_rounds`, `approval_minutes`) |
| `channels` | only `approval`, `im`, `jira`, `confluence` are accepted |
| `approvers`, `approval_key_env`, `retain_workspace`, `dashboard_url`, `storage_class` | |

Credentials are named *by* the config, not fixed: each channel's `token_env` must point at a non-empty env var; Feishu additionally needs `verification_token_env` and `encrypt_key_env`; `approval_key_env` must hold a ≥32-byte HMAC key unless the approval driver is `feishu`.

Sandbox env vars injected by the control plane: `AX_CONTROL_URL`, `AX_TASK_ID`, `AX_GENERATION`.

**When AX is on**, `PROMETHEUS_URL` and `LOKI_URL` must be HTTPS (`gateway/ax.go:44`), `AIOPS_DB` must be a durable SQLite path (the `memory` backend is rejected), and the control plane must run in-cluster (`KUBERNETES_SERVICE_HOST` is required). `KUBERNETES_SERVICE_HOST/PORT_HTTPS` are injected by Kubernetes.

`AIOPS_A2A_PEERS` registers the remote agents a workflow node may target: a JSON object of `{"alias":{"url":"https://host/base","token_env":"NAME"}}`. `url` must be HTTPS and carries no userinfo, query or fragment; the gateway appends `/message:send`. `token_env` names the env var holding the bearer token — the token itself is never stored in the control file. Peers without `token_env` are called unauthenticated. Only registered aliases are selectable in the editor, so a client cannot name an arbitrary destination.

## Tests

Tests are plain stdlib `testing` (no assertion library), use `t.Context()` and `t.TempDir()`, and drive the HTTP layer through `httptest.NewRequest`/`httptest.NewRecorder` rather than mocking handlers. `state` tests exercise the real SQLite store (including lease expiry and fencing); `model` tests use a fake `http.RoundTripper` to assert the request-body rewrites; `orchestration` tests stub the LLM with a `model.LLM` implementation. The AX tests cover the phase machine, delivery idempotency, and the routing equivalences (HTTP vs WS, `/v1/alertmanager` vs `/v1/gateway/webhook`). There are no tests for the `gateway/ui` frontend.

## Docs

`docs/closed-loop-design.md` is the **authoritative design document** for the closed-loop subsystem (design-review draft, 2026-12-03): component boundaries, the F01–F12 flow index, per-flow detail, and an acceptance drill. `docs/closed-loop-design.html` is a generated rendering of it — the `.md` is the source of truth. `docs/diagrams/closed-loop/` holds the 13 per-phase mermaid diagrams (`.mmd` + `.svg`); the top-level `docs/diagrams/{architecture,features,gateway-routing}.*` are **pre-AX** and do not show the closed-loop subsystem.

Note that the design doc's "AX egress gateway" is a *logical* component, not a separate process — the control plane performs the egress, and the sandbox's only network reach is control:8080 + DNS:53.

## Reference

| Concern | File |
| --- | --- |
| CLI roles and flags | `gateway/cli.go` |
| Unified event router | `gateway/event_router.go` |
| PagerDuty v3 adapter | `gateway/pagerduty.go` |
| Per-service webhooks | `gateway/service_webhook.go` |
| HTTP routing, incident API | `gateway/gateway.go` |
| Dashboard state, persistence, agent lifecycle | `gateway/control.go` |
| Dashboard assistant: operation catalog, proposals | `gateway/assistant.go` |
| Dashboard assistant chat page | `gateway/ui/assistant.js`, `gateway/ui/assistant.html` |
| AX gateway wiring | `gateway/ax.go` |
| Model profiles and activation | `gateway/models.go` |
| Per-agent protocol switches, WS stream | `gateway/agent_ingress.go` |
| Dashboard sessions | `gateway/session.go` |
| OAuth introspection | `gateway/oauth.go` |
| Env/config loading and validation | `gateway/config.go` |
| Evidence packet, prompts, report validation | `orchestration/investigate.go` |
| Report generation and agent construction | `orchestration/report.go`, `orchestration/agent.go` |
| Chat agent and session history | `orchestration/chat.go` |
| Worker loop, leases, retention | `orchestration/worker.go` |
| AX config and validation | `orchestration/closedloop/config.go` |
| AX phase machine, checkpoint, execute | `orchestration/closedloop/control.go` |
| AX runtime HTTP API | `orchestration/closedloop/api.go` |
| Pod/PVC provisioning, isolation, identity | `orchestration/closedloop/kubernetes.go` |
| Sandbox workflow | `orchestration/closedloop/runtime.go` |
| MCP sidecar and sandbox client | `orchestration/closedloop/transport.go` |
| Delivery outbox and connectors | `orchestration/closedloop/delivery.go`, `orchestration/closedloop/connectors.go` |
| Provider selection, compatible-API shim | `model/model.go`, `model/chat.go` |
| Prometheus/Loki clients | `skills/prometheus.go`, `skills/loki.go` |
| Snapshot catalog | `skills/evidence.go` |
| SKILL.md parsing | `skills/document.go` |
| AX MCP tool surface | `skills/task_mcp.go` |
| Incident queue schema | `state/store.go` |
| Task store schema and operations | `state/task.go` |
| Workflow definition, compile and validation | `orchestration/workflow/graph.go`, `orchestration/workflow/workflow_errors.go` |
| Workflow execution and loops | `orchestration/workflow/run.go`, `orchestration/workflow/fixed_loop.go` |
| Workflow canvas layout | `orchestration/workflow/canvas.go` |
| A2A peer calls | `orchestration/workflow/peer.go` |
| Workflow dashboard API | `gateway/workflows.go`, `gateway/workflow_tasks.go` |
| Workflow task schema | `state/workflow_task.go` |
| Workflow editor source | `frontend/workflow/` (built into `gateway/ui/workflow-dist/`) |
