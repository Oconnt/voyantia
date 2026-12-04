# 在本机或 Docker Compose 运行闭环任务

控制平面接收异步告警、保存审批并记录每次处置。配置文件中的 `backend` 决定在哪里执行任务。三种方式都使用同一套审批、处置、复检和事故查询流程。

| 后端 | 任务运行位置 | 等待审批时保留什么 |
| --- | --- | --- |
| `local` | 网关进程内的 Go ADK 工作流，共享进程权限，适合运行受信任的内置工具 | 每任务独立目录 |
| `docker` | 内部 bridge 网络上的非 root 任务容器 | 每任务命名卷 |
| `k8s` | 独立任务 Pod 和 MCP 伴生容器 | 每任务 PVC |

## 准备控制平面

从仓库根目录复制 `deploy/env.example` 为 `deploy/.env`、`deploy/services.example.json` 为 `deploy/services.json`。按主 README 设置网关权限、模型和服务目录。在 AX 配置的 `model_hosts` 中登记所选模型 API 的主机及非默认端口。使用持久化 SQLite 平台库，另行保留任务工作区。每套示例初始均启用只读诊断，下一节给出开启写处置的规则。[网关首次配置](../../README.md#启动常驻服务)

### 直接运行本机后端

```sh
cp -n deploy/ax/local.example.json deploy/ax.json
set -a
. ./deploy/.env
set +a
AIOPS_AX_CONFIG=deploy/ax.json GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)" go run ./cmd/aiops -serve deploy/services.json
```

默认访问 `http://127.0.0.1:8080/ui/`。`workspace_dir` 相对于 AX 配置文件解析，示例使用 `deploy/workspaces`。同一租户的目录由一个控制器独占。以服务方式运行时，可指定绝对路径，并用 `AIOPS_DB` 指向持久化数据库。

### Compose 部署，使用本机后端

```sh
cp -n deploy/ax/local.example.json deploy/ax.json
docker compose -f deploy/compose.yaml -f deploy/compose.ax.yaml up -d --build
```

任务运行在 Voyantia 服务容器内。状态卷同时保存平台库和 `/var/lib/voyantia/workspaces`。此方式只需一个服务容器。

### Compose 部署，使用 Docker 后端

准备 Docker Engine API 1.44 或以上版本，使用 Linux 容器。在 `deploy/ax-tls/` 放入服务端证书 `tls.crt`、私钥 `tls.key` 和签发 CA `ca.crt`。证书的 DNS SAN 应包含 `voyantia` 及客户端实际使用的域名，控制器的 UID 65532 需要能够读取证书和私钥。

```sh
docker build -t voyantia:ax-local .
docker image inspect --format '{{.Id}}' voyantia:ax-local
cp -n deploy/ax/docker.example.json deploy/ax.json
```

将输出的完整 `sha256:…` 填入 `deploy/ax.json` 的 `image`。已有该文件时按 Docker 示例调整其中的字段。也可填写已拉取到同一 Engine 的仓库镜像 digest。控制器使用本机 Unix 套接字创建任务容器。将套接字在控制器容器中呈现的数字组 ID 设置为 `DOCKER_SOCKET_GID`。Linux 默认安装可用下列命令，其他套接字位置可设置 `DOCKER_SOCKET_PATH`。

```sh
export DOCKER_SOCKET_GID="$(stat -c %g /var/run/docker.sock)"
docker compose -f deploy/compose.yaml -f deploy/compose.ax.yaml -f deploy/compose.ax-docker.yaml up -d --no-build
```

控制器同时连接业务网络与 `voyantia-ax-workers` 内部网络。任务容器只加入内部网络，使用 HTTPS 回连 `https://voyantia:8080`。每个任务只挂载自己的工作卷。Docker 套接字赋予控制器管理此 Engine 上容器的能力，请使用受信任的控制器及专用 Engine。Docker Desktop 可通过 `docker run --rm -v /var/run/docker.sock:/engine.sock --entrypoint stat voyantia:ax-local -c %g /engine.sock` 查询容器内的数字组 ID。启用 TLS 后通过证书覆盖的 HTTPS 域名访问 Dashboard。[Docker Engine 权限说明](https://docs.docker.com/engine/security/#docker-daemon-attack-surface)

## 开启人工审批、镜像恢复和复检

1. 在服务目录登记目标服务。在 `deploy/.env` 为控制器设置模型密钥、`PROMETHEUS_URL` 和所需观测凭据。模型需要能返回带证据引用的诊断。Prometheus 需提供该服务的请求率和错误比例。远程观测源使用 HTTPS；本机后端也支持控制器所在网络空间的数字回环地址。Compose 中的 `127.0.0.1` 指控制器容器自身。
2. 选择要操作的发布目标。已有 Kubernetes Deployment 时可直接使用[原生恢复规则](README.md#4-为预发服务启用审批处置)。在集群外连接时，在 AX 配置中设置 `kubernetes_api` 的 `url`、`ca_file` 和 `token_file`，后两者使用控制器可读的绝对路径。非 Kubernetes 服务可接入下文的 HTTP 发布接口。
3. 将下面字段合并到 `deploy/ax.json`。把示例地址、服务名、人员 ID 和镜像 digest 替换为实际值。示例选择飞书审批，将飞书凭据和 `CHECKOUT_RELEASE_TOKEN` 通过环境变量注入控制器。也可按部署指南使用签名的企业审批适配器。`dashboard_url` 指审批渠道可达的企业 HTTPS 网关根地址，供事故链接与适配器回调使用。[飞书配置和企业审批回调](README.md#4-为预发服务启用审批处置)

```json
{
  "dashboard_url": "https://ops.example.com",
  "approvers": ["ou_REPLACE_WITH_APPROVER"],
  "channels": {
    "approval": {
      "driver": "feishu", "url": "https://open.feishu.cn/open-apis",
      "app_id": "cli_REPLACE", "target": "oc_REPLACE", "tenant_key": "REPLACE",
      "token_env": "FEISHU_APP_SECRET", "verification_token_env": "FEISHU_VERIFICATION_TOKEN",
      "encrypt_key_env": "FEISHU_ENCRYPT_KEY"
    }
  },
  "rules": {
    "checkout": {
      "target_driver": "http", "deployment": "checkout",
      "target_url": "https://releases.example.com/services/checkout",
      "target_token_env": "CHECKOUT_RELEASE_TOKEN",
      "restore_image": "registry.example.com/checkout@sha256:0000000000000000000000000000000000000000000000000000000000000000",
      "min_request_rate": 5, "max_error_ratio": 0.02,
      "interval_seconds": 300, "healthy_windows": 2, "max_rounds": 6, "approval_minutes": 30
    }
  }
}
```

### HTTP 发布接口约定

请由实际管理服务版本的发布系统实现以下操作。发布目标 URL 固定到一个资源。控制器使用 `Authorization: Bearer <发布令牌>` 调用。远程发布端使用 HTTPS，仅同机数字回环地址支持 HTTP。

| 请求 | 发布服务行为 |
| --- | --- |
| `GET` | 返回 200、强 `ETag`（如 `"rev-42"`）和 JSON。字段为资源稳定标识 `uid`、当前镜像 `image`、就绪状态 `ready` 及最近动作 `action_id`。资源重建须更换 UID，资源变更须更新 ETag。 |
| `PUT` | 检查 `If-Match`、`uid`、`expected_image`，按 `Idempotency-Key` 去重。请求体含 `uid`、`expected_image`、目标 `image` 和 `action_id`。原子保存目标镜像及动作 ID，提交后让 GET 能立即读到两者，完成发布后更新 `ready`。前置条件失效返回 412。 |

控制器先读当前版本，批准后再次核对，写入后读回动作 ID 和镜像。处置响应丢失时，控制器依据读回结果决定进入复检或转人工。复检同时检查目标就绪、请求量与错误比例。

### 触发和验收

重新加载调整后的环境并重启控制器。Compose 使用原来的文件组合执行 `up -d --force-recreate`。在「Agent 管理」启动目标 Agent，在「接入配置」启用相应入口并设置归属。可用预发服务发送一个通用告警事件。

```sh
curl --fail-with-body "$VOYANTIA_URL/v1/gateway/webhook" \
  -H "Authorization: Bearer $AIOPS_WEBHOOK_TOKEN" -H 'Content-Type: application/json' \
  -d '{"id":"staging-checkout-245","type":"alert","service":"checkout","source":"release-bot","name":"CheckoutErrors","message":"预发发布后错误率升高"}'
```

在「事故查询」打开回执中的事故 ID。异常指标满足规则、诊断引用相应证据并提出恢复后，任务进入等待审批。核对审批卡上的目标和版本后批准，观察执行代次增加、动作回执以及各轮复检。达到连续健康窗口数后，报告显示「已验证恢复」。普通消息及证据不足的告警会生成诊断报告。

## 升级和切换

旧 AX 配置省略 `backend` 时继续使用 Kubernetes；`max_pods` 继续有效，新配置可使用 `max_concurrent`。每个任务保存入队时的执行后端和工作区位置。使用同一 SQLite 平台库切换后端前，先在原后端结束或取消在途任务并完成回收；等待审批、等待归档的任务仍归原后端。备份时同时保存平台数据库、管理配置和正在使用的工作区。外部渠道保留原有通知记录和审批回执。
