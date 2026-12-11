# Voyantia AIOps Agent

Voyantia 帮助值班人员排查服务告警。收到 Alertmanager 通知后，它会查询 Prometheus 指标或 Loki 日志统计，关联近期发布，生成包含影响范围、证据、根因假设和处置建议的报告。启用闭环任务后，可由本机、Docker 容器或 Kubernetes Pod 执行同一套诊断、人工审批、镜像恢复、复检和归档流程。

## 选择闭环执行后端

通过 `AIOPS_AX_CONFIG` 指定 JSON 配置，在文件中设置 `backend`。选择方式取决于任务需要在哪里运行。

| 部署方式 | 配置 | 工作区 |
| --- | --- | --- |
| 本机二进制，或单个 Compose 服务容器 | `local` | 持久目录 |
| Compose 控制器，每个任务独立运行 | `docker` | Docker 命名卷 |
| Kubernetes 控制器和任务 Pod | `k8s` | PVC |

例如，先按下方「启动常驻服务」准备环境和服务目录，再运行以下命令即可在 Compose 中启用本机后端。

```sh
cp -n deploy/ax/local.example.json deploy/ax.json
docker compose -f deploy/compose.yaml -f deploy/compose.ax.yaml up -d --build
```

配置审批渠道、Prometheus 以及目标服务的恢复规则后，从「接入配置」发送异步告警，在「事故查询」跟踪计划、动作回执及各轮复检。本机和 Docker 后端均可连接企业发布服务或指定的 Kubernetes Deployment。[本机和 Compose 部署及处置配置](deploy/ax/portable.md) · [Kubernetes 部署](deploy/ax/README.md)

## 快速体验

在项目根目录执行以下命令，查看示例服务 `checkout` 最近 60 分钟的告警、指标和变更。此操作需要 Go 1.26.10 或更高版本，无需模型密钥。时间窗口以快照记录的时间为准。

```sh
go run ./cmd/aiops -evidence checkout -minutes 60
```

要生成研判报告，请先在当前终端设置模型凭据（默认 Gemini 使用 `GOOGLE_API_KEY`），再运行：

```sh
go run ./cmd/aiops -ask 'checkout 发布后 5xx 上升。请列出支持各项根因假设的证据，并说明如何验证恢复。'
```

排查自己的服务时，用 `-snapshot /path/to/incident.json` 指定脱敏快照，并将问题中的服务名换成实际名称。运行研判时，问题和相关证据会发送给选定的模型服务。[快照格式示例](skills/example/incident.json)

如果本地运行出现 `exec format error`，用 `go env GOOS GOARCH GOHOSTOS GOHOSTARCH` 核对构建目标和主机平台。若 Apple Silicon Mac 上的目标是 `linux/arm64`，可仅为本次运行指定 macOS：

```sh
GOOS=darwin GOARCH=arm64 go run ./cmd/aiops -evidence checkout -minutes 60
```

## 选择大模型

CLI 从当前终端读取配置，Docker Compose 从 `deploy/.env` 读取。设置 `AIOPS_MODEL_PROVIDER` 和账号已开通的模型 ID `AIOPS_MODEL_NAME`。密钥可使用下表中的厂商变量，也可使用优先级更高的 `AIOPS_MODEL_API_KEY`。默认继续使用 Gemini 和已有的 `GEMINI_MODEL` 配置。

| 服务 | AIOPS_MODEL_PROVIDER | 厂商密钥变量 |
| --- | --- | --- |
| OpenAI GPT | `openai` 或 `gpt` | `OPENAI_API_KEY` |
| Anthropic Claude | `claude` | `ANTHROPIC_API_KEY` |
| Google Gemini | `gemini` | `GOOGLE_API_KEY` |
| xAI Grok | `grok` | `XAI_API_KEY` |
| DeepSeek | `deepseek` | `DEEPSEEK_API_KEY` |
| Kimi | `kimi` | `MOONSHOT_API_KEY` |
| MiniMax | `minimax` | `MINIMAX_API_KEY` |
| 通义千问 | `qwen` | `DASHSCOPE_API_KEY` |

例如，当前终端已设置 `DEEPSEEK_API_KEY` 时，可运行：

```sh
AIOPS_MODEL_PROVIDER=deepseek AIOPS_MODEL_NAME='<账号已开通的模型 ID>' \
  go run ./cmd/aiops -ask '排查 checkout 告警并列出证据'
```

Kimi、MiniMax 和 Qwen 默认使用中国大陆端点。国际区或企业网关可通过 `AIOPS_MODEL_BASE_URL` 指定对应的 API 基址。接入其他兼容 Chat Completions 的服务时，选择 `openai-compatible`，填写基址、模型 ID 和 `AIOPS_MODEL_API_KEY`。基址应包含服务要求的版本前缀，例如 `https://gateway.example.com/v1`。交互排查请选择支持函数调用的模型。更改 Compose 环境配置后，执行 `docker compose -f deploy/compose.yaml up -d` 更新容器。

使用 MiniMax 的 Anthropic 兼容端点时，厂商选 `minimax`，服务地址填 `https://api.minimaxi.com/anthropic`，模型名称填账号实际使用的模型 ID。

### 在 Dashboard 切换模型

打开 `/ui/`，使用管理员令牌连接，在「模型管理」中点击「添加模型」。选择厂商，填写模型 ID 和 API Key。使用企业网关或自建服务时，填写完整 API 基址（含服务要求的版本前缀）。

「测试连接」会发送一次简短的推理请求，可能产生少量费用。保存后，在「Agent 管理」展开目标 Agent 的「操作 → 模型配置」，选择模型并点击「启用模型」。连接验证成功后，新任务使用选定配置，进行中的任务使用原配置完成。编辑模型后，需要为使用它的 Agent 重新启用才能应用修改。首次配置时，启用模型后即可在「Agent 管理」启动 Agent。

已保存的 API Key 以明文存放在 `AIOPS_CONTROL_FILE` 指定的文件中，文件权限为 `0600`。请保护该文件及其备份，远程管理时使用 HTTPS。编辑同一厂商、同一地址的配置时，API Key 留空即可沿用。

## 启动常驻服务

准备 Docker Compose。仅使用 Dashboard 时，模型和监控数据源均可稍后配置。从项目根目录执行以下命令，创建本地配置：

```sh
cp -n deploy/env.example deploy/.env
cp -n deploy/services.example.json deploy/services.json
chmod 600 deploy/.env
```

1. 在 `deploy/.env` 填写下表对应的模型配置。需要采集指标或日志时，分别设置 `PROMETHEUS_URL` 或 `LOKI_URL`。按监控平台要求填写对应的 `PROMETHEUS_TOKEN`、`LOKI_TOKEN` 和 `LOKI_TENANT`。
2. 默认使用静态令牌。分别为 `AIOPS_WEBHOOK_TOKEN`、`AIOPS_OPERATOR_TOKEN`、`AIOPS_CHANGE_TOKEN` 和 `AIOPS_METRICS_TOKEN` 填写不同的随机值，每个值至少 32 字节。可用 `openssl rand -hex 32` 每次生成一个。
3. 在 `deploy/services.json` 填写实际服务名、负责人、排障手册和检查步骤。服务名应与告警的 `service` 标签一致。容器用户 UID 65532 需要能读取此文件。

```sh
docker compose -f deploy/compose.yaml up -d --build
curl -fsS http://127.0.0.1:8080/readyz
```

收到 `{"status":"ready"}` 后，可在部署主机上打开值班页面。默认监听宿主机回环地址；团队远程访问时，在组织的 HTTPS 网关后发布服务。[本机值班页面](http://127.0.0.1:8080/ui/)

**企业 OAuth** 可替代四个静态令牌。一起填写 `AIOPS_OAUTH_INTROSPECTION_URL`、`AIOPS_OAUTH_CLIENT_ID`、`AIOPS_OAUTH_CLIENT_SECRET` 和 `AIOPS_OAUTH_AUDIENCE`。身份服务需提供 HTTPS 令牌内省端点。为值班查询、失败重试、告警接入、变更登记和指标抓取分别授予 `incidents:read`、`incidents:retry`、`alerts:write`、`changes:write` 和 `metrics:read` 权限。

## 使用管理控制台

打开 `/ui/`。静态鉴权模式下，在 `deploy/.env` 设置独立的 `AIOPS_ADMIN_TOKEN`（至少 32 字节），重新执行 Compose 启动命令，然后在独立登录页输入管理员令牌。登录状态有效期为 8 小时，刷新或打开同一实例的新标签页可继续使用。点击控制台右上角「退出登录」结束会话。网关重启或令牌失效后需重新登录。OAuth 模式使用具有 `dashboard:manage` 权限的访问令牌。登录后从「事故查询」查看事故列表和详情，页面沿用管理员会话。直接调用值班 API 时继续使用值班令牌。

- **Agent 管理**支持新增、编辑名称和说明、启动、停止、重启和删除 Agent。新增后默认停止，可在该行分别配置模型和技能。Gateway 会将新事件分配给指定的 Agent，或从已开启相应协议的运行中 Agent 里随机选择。停止或删除只影响所选 Agent，历史事故保留。展开该行的「操作」，点击「模型配置」进入独立页面，可从已保存模型或环境配置中选择模型并点击「启用模型」。点击同一菜单中的「技能配置」，勾选已安装技能后保存，可全部取消。所选技能用于后续研判。页面显示 Agent 状态、模型、工作线程和事故队列。停止会取消研判并释放未完成任务，网关继续接收告警。启动后恢复消费队列。点击刷新可获取最新状态。
- **Agent 对话**：在列表中展开目标 Agent 的「操作 → 对话」，输入问题后点击「发送」。对话使用该 Agent 已启用的模型、技能和已配置的指标或日志工具。停止事故消费时仍可对话。追问携带最近最多 10 轮上下文，刷新页面或点击「新对话」会清空本页记录。
- **技能**支持搜索已安装技能、从内置库安装、创建和导入单文件 `SKILL.md`。在 YAML 开头填写 `name`（如 `latency-triage`）和 `description`（何时使用），在 Markdown 正文写执行步骤。新研判任务按描述参考 Agent 已选用的技能。可随时编辑、导出或卸载。当前支持自包含文本技能，单文件上限 16 KiB。
- **技能市场**位于「技能 → 技能市场」。输入关键词搜索 SkillsMP，点击「预览并导入」查看来源仓库的 `SKILL.md`，确认后点击「安装到我的技能」。安装后可在 Agent 的「技能配置」中选择。网关需要能够访问 `skillsmp.com` 和 `raw.githubusercontent.com`；默认使用匿名搜索额度，也可在服务端设置 `SKILLSMP_API_KEY`。 [SkillsMP API 文档](https://skillsmp.com/docs/api)
- **服务配置**用于维护服务负责人、排障手册、检查步骤和可选的 Prometheus 记录规则。
- **存储配置**可查看当前后端并保存下一次网关启动使用的后端。切换前先处理原队列并备份数据。连接位置由部署环境的 `AIOPS_DB` 提供。控制台的 Agent 重启按钮只重启研判工作线程；应用存储配置请运行 `docker compose -f deploy/compose.yaml restart voyantia`。

登录控制台后，点击页面右侧的机器人图标打开「系统 AI 助手」。选择已保存的模型，或使用默认模型。可以输入“列出 Agent 和各自启用的模型”“创建一个由 SRE Agent 生成告警摘要的工作流”或“把 open 的说明改为发布复核”。查询直接显示答复。运行任务和修改配置会显示目标与参数，点击确认按钮后可查看管理接口的回执。新增模型或 Webhook 所需的密钥在确认卡片的密码框中填写。

管理配置第一次保存后以 `AIOPS_CONTROL_FILE` 为准。Compose 将它放在持久卷的 `/var/lib/voyantia/control.json`。直接运行二进制时默认写入工作目录下的 `voyantia-control.json`。备份时请保留此文件。

## 构建并运行工作流

1. 进入「工作流管理 → 新建工作流」，在顶部填写业务名称。初始画布包含相连的开始和结束节点，可直接保存并运行。
2. 从左侧节点库拖入 Agent、条件分支或循环复检节点，也可点击组件添加。在右侧属性面板中选择执行目标、填写角色与任务并编辑输入和输出字段。开始节点定义运行输入，结束节点收集该路径的输出。
3. 将输出圆点拖到下游输入圆点。绿色表示允许连接，红色表示类型、来源数量或环路校验未通过。跨类型连接可先在画布左下角选择「解析 JSON」或「转为字符串」，再连接端口。把多个上游输出拖到同一 Agent 或循环复检节点的文本或数组输入，可追加来源。输入旁显示来源数，悬停可看合并顺序。运行时等待所有上游，按连线顺序用空行分隔文本或依次拼接数组。要改接某一路，先点选该线再拖动端点。同一条件分支的 yes 和 no 可以同时连到同一结束字段，结束节点接收实际命中的一路。整行字段都可拖放。点选连线也可在「连接属性」里选择两端的节点、字段及转换规则。选中连线或节点后按 Delete 或 Backspace 删除。
4. 使用滚轮缩放，拖动空白处或按空格拖动平移，Shift 拖动框选多个节点。工具栏支持撤销、重做和自动布局。保存后再次打开，节点会回到保存时的位置。
5. 在画布或工作流列表点击「运行」，按开始节点的字段填写输入，点击「开始运行」。弹窗会切换到该任务的执行结果。关闭弹窗或刷新页面后任务继续执行，可以再次运行同一个工作流并提交不同输入。每个网关最多同时执行 4 次工作流。
6. 在画布或工作流列表点击「任务列表」，可筛选运行中和已结束的任务。打开任务可查看提交时的工作流拓扑，运行中的节点状态会自动刷新。点击节点查看这一路实际绑定的输入、输出、复检轮次和失败原因，也可以单独取消正在执行的任务。SQLite 后端按配置的保留期限保存运行记录，内存后端的记录仅在本次服务运行期间可用。

条件分支只在命中的 yes 或 no 端口输出 value。在「循环复检 → 固定轮数 · 并行成员」中设置轮数，添加各成员的执行目标和角色。在「输出签名」里增删字段和选择类型。在「完整记录输出字段」中选数组可将每轮原文传给裁判，选字符串可直接连到结束节点的文本输入。若添加其他字段，可指定一名成员在末轮后额外调用一次，依据完整记录生成这些字段。按条件复检把上一轮输出传回当前节点，布尔结束字段为 true 时放行，达到轮数上限时结束本次运行。手动运行会按需调用每个本机 Agent 已启用的模型，即使它的后台告警消费处于停止状态也可以运行。模型或远程服务已受理的请求可能在取消后继续执行。

画布使用的类型包括 `string`、`number`、`boolean`、`object`、`array`，也支持旧工作流的 `string[]`。旧拓扑首次打开时自动布局，保存时升级为 v2。 [工作流 DSL](docs/workflow-v2.schema.json) · [业务示例](docs/workflow-v2.example.json)

**连接远程 Agent**　远端需支持 A2A 1.0 HTTP+JSON 的同步 `SendMessage`。在网关进程环境或 Compose 的 `deploy/.env` 中登记端点并重启服务，随后可在节点的「执行目标」中选择对应别名。

```dotenv
AIOPS_A2A_PEERS='{"review":{"url":"https://agents.example.com/review","token_env":"REVIEW_A2A_TOKEN"}}'
REVIEW_A2A_TOKEN=替换为对端签发的令牌
```

`url` 填写对端公布的 HTTPS 服务基址，网关会追加 `/message:send`。无需认证的端点可省略 `token_env`。请求包含角色说明和本节点的映射输入，远端应在直接消息或已完成任务的产物中返回一个 JSON 对象（数据部分或 JSON 文本），字段须与节点输出签名一致。[A2A 协议说明](https://a2a-protocol.org/latest/specification/)

## 通过 Gateway 投递事件

打开 Dashboard，在左侧导航点击「接入配置」。在「Agent 接收协议」中按行勾选 Webhook 或 WebSocket 并保存，新 Agent 默认开启 Webhook。在「网关地址」中，选择「随机运行中的 Agent」或具体 Agent，即可复制两种协议的地址。Agent 列表的「操作」菜单也支持直接复制定向地址。

| 接入方式 | 地址 | 请求与回执 |
| --- | --- | --- |
| Webhook | `POST /v1/gateway/webhook` | 每次提交一个标准事件，也可提交原生 Alertmanager v4 批次 |
| WebSocket | `GET /v1/gateway/stream` | 升级连接后每个 JSON 文本帧提交一个标准事件，逐帧返回投递结果 |

例如，向 Gateway 提交一次发布摘要任务。在 HTTP 请求或 WebSocket 握手时携带 `Authorization: Bearer <接入令牌>`。静态模式使用 `AIOPS_WEBHOOK_TOKEN`，OAuth 模式使用具备 `alerts:write` 权限的令牌。远程部署时使用 HTTPS 或 WSS，并允许反向代理转发 WebSocket Upgrade。

```sh
curl -sS "$AIOPS_URL/v1/gateway/webhook" \
  -H "Authorization: Bearer $AIOPS_WEBHOOK_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"id":"deploy-245","type":"message","source":"release-bot","message":"请生成发布摘要","payload":{"version":"v2.4","service":"checkout"}}'
```

WebSocket 可以直接发送相同的 JSON。业务任务使用 `type: "message"`，在 `message` 中填写提示词，`payload` 可以携带 JSON 数据。告警使用 `type: "alert"`，还需填写已登记的 `service` 和告警名称 `name`。两种事件都需要调用方提供稳定的 `id`、来源 `source` 和正文 `message`。可用 RFC 3339 格式的 `time` 传入发生时间，省略时采用网关接收时间，统一按 UTC 保存。

- **指定 Agent**。使用页面复制的 `?agent_id=…` 地址，或在事件顶层填写 `agent_id`。同时填写时两处须一致。目标已停止时事件进入其队列，待启动后处理。目标不存在返回 404，协议已关闭返回 403。
- **随机分发**。省略目标后，网关为每个新事件等概率选取一个运行中且开启相应协议的 Agent。没有候选或队列已满时返回 503，调用方可稍后重发。在共享 WebSocket 连接上，每帧独立选路。
- **回执与查询**。队列保存成功后返回 `{"status":202,"incident_id":"…","agent_id":"…"}`。打开 Dashboard 的「事故查询」，或使用值班令牌请求 `GET /v1/incidents/{incident_id}` 查看处理状态。完成后，业务消息的回复在 `report.reply`，告警的研判结果在 `report`。Alertmanager 批次回执保留 `ids`，并在 `events` 中列出每条已接收告警的归属。
- **断线重发**。收到确认前，可用相同的来源、类型、目标、服务和事件 ID 重发，包括在两种协议间切换。记录保留期间，同一标准事件沿用首次入队的内容和归属。自定义存储后端需要支持按 Agent 领取、唯一事件键去重和批量原子入队。
- **已有接入**。`/v1/alertmanager`、`/v1/agents/{agent_id}/webhook` 和 `/v1/agents/{agent_id}/stream` 继续可用。旧版专属 WebSocket 的 `id/service/name/message/at` 消息格式继续有效。

![Gateway 事件投递架构](docs/diagrams/gateway-routing.svg)

### 自定义服务 Webhook

在左侧「接入配置」为接收方开启 Webhook 并保存，随后在「自定义 Webhook 服务」点击「新增服务」，选择绑定的 Agent，填写服务标识（例如 `release-bot`）、提示词并生成服务令牌。保存后可分别复制「异步投递」和「同步回复」地址。每个服务独立鉴权，可随时编辑提示词、更换令牌或删除服务。

例如配置提示词 `根据版本 {release.version} 和测试摘要 {tests.summary}，列出发布前需要确认的问题。`，调用方可直接推送自己的 JSON。将「同步回复」地址与服务令牌分别放入 `HOOK_URL` 和 `HOOK_TOKEN`：

```sh
curl -fsS "$HOOK_URL" -H "Authorization: Bearer $HOOK_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"release":{"version":"v2.4"},"tests":{"summary":"支付链路仍有两项未验收"}}'
```

响应为 HTTP 200 和 `{"reply":"…"}`。普通模板会附上完整数据。可用 `{__raw__}` 在模板中引用完整 JSON，用 `{release.version}` 引用单个字段。使用字段占位符时仅发送引用的字段，缺失字段返回 422。开启「允许请求自带提示词」后，改为发送 `{"prompt":"根据 {release.version} 写一句发布通知","payload":{"release":{"version":"v2.4"}}}`；省略 prompt 时使用已保存的模板。

使用「异步投递」地址 `POST /v1/gateway/services/{agent_id}/{service}` 发送同样的业务 JSON，即可让 Gateway 渲染提示词并将任务投递给绑定 Agent。建议发送稳定的 `Idempotency-Key` 请求头，以便超时重试时获取同一回执。省略时每次请求创建独立事件。

使用「同步回复」地址时，每次调用独立运行，使用目标 Agent 已启用的模型、技能和只读工具。接口同步等待最多 90 秒，重新提交会触发新的推理。停止自动事故研判期间仍可使用。关闭该 Agent 的 Webhook 开关会同时停用告警和自定义服务的 HTTP 接入。

## 接入告警并查看第一份报告

1. 在现有 Alertmanager 配置中添加 Voyantia 接收器，把 webhook 地址换成实际的 `https://<网关域名>/v1/alertmanager`，配置告警接入令牌并启用 `send_resolved: true`。保留团队现有通知路由。[接收器配置示例](deploy/alertmanager.receiver.yaml)
2. 在预发环境触发一条带有已登记 `service` 标签的告警。也可以运行下面的验收命令。脚本需要 `curl`、`jq`，以及已导出到当前终端的 `AIOPS_WEBHOOK_TOKEN` 和 `AIOPS_OPERATOR_TOKEN`。它会创建测试事故并调用模型。
3. 打开 `/ui/incidents.html`，使用统一登录后按服务名查询。选择状态为 `completed` 的事故，查看报告中的事实及对应证据 ID，再核对根因假设和建议操作。触发报告与恢复报告共享 `correlation_id`。

```sh
AIOPS_URL=http://127.0.0.1:8080 AIOPS_SERVICE=checkout sh deploy/smoke.sh
```

验收时将 `checkout` 换成已有监控数据的预发服务。成功时脚本会输出事故详情，其中包含报告和至少一个有效监控观测值。

## 登记发布变更

发布完成后，可让 CI 向 `POST /v1/changes` 提交服务名、发布 ID、实际发布时间和脱敏摘要。以下示例用于刚刚完成的发布。先设置 `AIOPS_CHANGE_TOKEN`，再替换发布 ID 和版本。历史发布请使用实际发生时间。

```sh
AIOPS_URL=http://127.0.0.1:8080
curl -fsS -X POST "$AIOPS_URL/v1/changes" \
  -H "Authorization: Bearer $AIOPS_CHANGE_TOKEN" \
  -H 'Content-Type: application/json' \
  --data "$(jq -nc --arg at "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" \
    '{id:"deploy-245",service:"checkout",at:$at,summary:"发布 checkout v2.4.5"}')"
```

## 值班排障

| 现象 | 操作 |
| --- | --- |
| 页面查不到告警 | 核对 Alertmanager 路由和服务名。Webhook 响应中的 `ignored` 表示有告警属于未登记的服务。 |
| 报告缺少指标 | 检查容器访问监控源的地址和凭据，并核对 `service` 标签。默认 Prometheus 查询使用 `http_requests_total` 和 `http_request_duration_seconds_bucket`。指标命名不同时，可在服务配置的 `prometheus_rules` 中填写对应记录规则。 |
| 事故显示 `failed` | 查看事故详情中的 `failure` 和服务日志。修复原因后，携带值班令牌向 `POST /v1/incidents/{id}/retry` 发起重试。 |
| 需要监控队列或服务可用性 | 配置 Prometheus 抓取 `/metrics`，按需启用队列容量和研判失败告警。[抓取配置](deploy/prometheus.scrape.yaml) · [告警规则](deploy/prometheus.rules.yaml) |

查看最近 100 条服务日志：

```sh
docker compose -f deploy/compose.yaml logs --tail=100 voyantia
```

默认使用 SQLite 持久卷，终态事故与变更保留 30 天。可用 `AIOPS_RETENTION_DAYS` 调整保留期。备份时使用 SQLite 的 `.backup`，或停服后备份完整数据目录。[部署参数](deploy/env.example)
