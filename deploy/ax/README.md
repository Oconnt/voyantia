# 在 Kubernetes 上运行 Voyantia 闭环任务

每个租户使用独立的控制平面、任务命名空间与平台数据库。控制平面常驻，异步事件按任务创建 Pod 和工作区 PVC。人工聊天、同步 Webhook 与离线 CLI 仍使用原入口。建议先在预发运行只读诊断，再为指定服务启用受审批的镜像恢复。

本机二进制、单容器 Compose 和独立 Docker 任务容器的部署步骤见[本机和 Compose 闭环指南](portable.md)。

## 1. 准备镜像、存储和身份

构建仓库的 Dockerfile，将镜像推送到集群可访问的仓库。将同一镜像的完整仓库名和真实 SHA-256 digest 写入本目录的 `control.yaml` 与自己的 `ax.json`。示例中的全零 digest 需要替换。

确认集群的 CSI 驱动支持 `ReadWriteOncePod`，有可用的默认 StorageClass（或分别指定控制平面 PVC 和任务的 StorageClass），网络插件实际执行 NetworkPolicy。示例使用 kube-system 中标签为 `k8s-app=kube-dns` 的集群 DNS。使用 NodeLocal DNS 的集群需让任务使用能被该策略放行的集群 DNS 地址。请先验证隔离 Pod 无法直接访问模型和生产服务。

从仓库根目录执行以下准备操作。示例使用内部服务名 `voyantia-control.voyantia-system.svc`，服务端证书须包含这个 DNS SAN。证书、私钥和签发 CA 均由部署方提供。

```sh
kubectl apply -f deploy/ax/namespaces.yaml
kubectl apply -f deploy/ax/access.yaml
kubectl apply -f deploy/ax/egress.yaml
kubectl -n voyantia-system create secret tls voyantia-control-tls --cert=tls.crt --key=tls.key
kubectl -n voyantia-tasks create configmap voyantia-control-ca --from-file=ca.crt
```

## 2. 启动只读诊断

将 `ax.example.json` 复制为 `ax.json`。设置租户、镜像、模型服务的 HTTPS 域名及端口、任务并发数和总超时。用 `dashboard_url` 设置值班人员可访问的 HTTPS 入口，飞书卡片会附上事故详情链接。任务命名空间专用于 Voyantia，调度器在创建沙箱前检查隔离策略。模型、Prometheus、Loki、IM 和归档凭据保存在控制平面。

准备 `controller.env`。填入仓库 `deploy/env.example` 中的独立网关令牌，以及选定模型的名称和密钥。按需加入 `PROMETHEUS_URL`、`LOKI_URL` 和对应的令牌，使用 HTTPS 地址。启用写处置需要可用的请求率和错误比例指标。将公司 CA 安装到控制平面信任库，以便验证内部 HTTPS 服务。

```sh
kubectl -n voyantia-system create secret generic voyantia-controller-secrets --from-env-file=controller.env
kubectl -n voyantia-system create configmap voyantia-config --from-file=ax.json --from-file=services.json=deploy/services.example.json
kubectl apply -f deploy/ax/control.yaml
kubectl -n voyantia-system rollout status deployment/voyantia-control
```

向企业 HTTPS 入口暴露 Dashboard 和事件 API。需要外部审批时，同时暴露对应的审批回调。沙箱通过集群内 TLS Service 调用 `/v1/ax/runtime/`，无需为此路径设置公网入口。示例使用 SQLite、单副本和 Recreate 更新策略；部署前备份平台卷和 Dashboard 配置。变更 AX 配置或 Secret 后重启控制平面。

## 3. 投递并跟踪事件

登录 Dashboard，在「接入配置」选择目标并复制 Webhook 或 WebSocket 地址。Gateway 将收到的业务通知转换为内部事件，再确认归属。注册自定义 Webhook 后可直接发送业务 JSON。通用 WebSocket 使用约定的 JSON 文本帧。PagerDuty v3 使用 Webhook Subscription，订阅 `incident.triggered` 和 `incident.resolved`，配置自定义请求头 `Authorization: Bearer <接入令牌>`。将 PagerDuty 服务 ID 或与其 summary 相同的名称登记在服务目录中。

```sh
curl --fail-with-body "$VOYANTIA_URL/v1/gateway/webhook" \
  -H "Authorization: Bearer $AIOPS_WEBHOOK_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"id":"deploy-245","type":"message","source":"release-bot","message":"请总结这次发布","payload":{"version":"2.4"}}'
```

`202` 回执中的 `incident_id` 可用于「事故查询」。详情显示各阶段的时间、Pod 代次、审批、处置回执、各轮复检和各渠道的投递状态。也可携带值班令牌查询 `GET /v1/incidents/{incident_id}`。指标端点 `/metrics` 使用独立的指标令牌。任务尚未领取生产动作时，可在详情页点击「取消任务」。审批和执行竞争时以平台状态版本决定先后。自定义服务重试应沿用同一 `Idempotency-Key`。

## 4. 为预发服务启用审批处置

将下面的字段合并到 `ax.json`。将示例服务、审批人 Open ID、聊天群 ID、应用 ID、租户标识、归档位置、阈值和已验证的镜像 digest 替换为实际值。对应 Secret 环境变量由部署方注入。示例的 `interval_seconds` 为 300，每轮分别检查 Deployment 就绪、请求率及五分钟错误比例。审批超时和复检均受任务总截止时间限制。

```json
{
  "approvers": ["ou_REPLACE_WITH_APPROVER"],
  "rules": {
    "checkout": {
      "namespace": "staging", "deployment": "checkout", "container": "app",
      "restore_image": "registry.example.com/checkout@sha256:0000000000000000000000000000000000000000000000000000000000000000",
      "min_request_rate": 5, "max_error_ratio": 0.02,
      "interval_seconds": 300, "healthy_windows": 2, "max_rounds": 6, "approval_minutes": 30
    }
  },
  "channels": {
    "approval": {
      "driver": "feishu", "url": "https://open.feishu.cn/open-apis", "app_id": "cli_REPLACE",
      "target": "oc_REPLACE", "tenant_key": "REPLACE", "token_env": "FEISHU_APP_SECRET",
      "verification_token_env": "FEISHU_VERIFICATION_TOKEN", "encrypt_key_env": "FEISHU_ENCRYPT_KEY"
    },
    "im": {
      "driver": "feishu", "url": "https://open.feishu.cn/open-apis", "app_id": "cli_REPLACE",
      "target": "oc_REPLACE", "token_env": "FEISHU_APP_SECRET"
    },
    "jira": {
      "driver": "jira", "url": "https://example.atlassian.net", "target": "OPS",
      "issue_type": "Task", "user": "ops@example.com", "token_env": "JIRA_API_TOKEN"
    },
    "confluence": {
      "driver": "confluence", "url": "https://example.atlassian.net",
      "target": "123456", "user": "ops@example.com", "token_env": "CONFLUENCE_API_TOKEN"
    }
  }
}
```

飞书企业自建应用需启用机器人并加入目标群，开通发消息权限，在事件与回调中配置加密、验证令牌及 `card.action.trigger`。事件回调地址使用 `https://<企业入口>/v1/ax/approvals/feishu`。审批按钮绑定租户、事故、计划摘要和截止时间。只有配置的审批人可决定。Jira Cloud 使用项目 key 和工单类型名称，Confluence Cloud 使用数字 space ID。[飞书消息接口](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/create) · [Jira 工单接口](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/) · [Confluence 页面接口](https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-page/)

核对 `deploy/ax/remediation.example.yaml` 与以上规则一致，在目标预发命名空间应用它。该 Role 将 get 和 patch 限于指定 Deployment。沙箱服务账号没有这个权限。关闭某个服务的变更能力时，移除其恢复规则及相应的 Kubernetes 写授权。审批期间更改写策略、目标 UID、资源版本或镜像将使原计划无法执行。

## 5. 接入钉钉或企业投递服务

内置渠道可与企业适配器混用。适配器使用 `{"driver":"adapter","url":"https://connector.example.com/deliveries","token_env":"CONNECTOR_TOKEN"}`。对于审批，设置顶层 `approval_key_env` 指向包含至少 32 字节签名密钥的 Secret 环境变量。

常驻投递器向 `<url>/<投递键的 SHA-256>` 发送 PUT，携带 Bearer 和 `Idempotency-Key`。正文包含 tenant、task、channel 和 key，审批还包含 plan、approval 与回调，结案包含固定版本报告及摘要。适配器负责以该键创建或查找同一外部对象，成功应返回 2xx 及 `{"id":"外部对象ID"}`。请勿把普通钉钉群机器人的发送 URL 直接填为该接口。

企业适配器验证原始渠道回调和用户身份后，将下列 JSON POST 到企业入口的 `/v1/ax/approvals`。请求头 `X-AX-Timestamp` 为 Unix 秒，`X-AX-Signature` 为 HMAC-SHA256 的十六进制小写值，签名输入是时间戳、英文句点和原始 HTTP body 字节。批准或拒绝使用 `approved` 或 `denied`。

```json
{"tenant":"operations","task":"事故ID","approval":"审批ID","digest":"计划摘要","actor":"渠道认证过的审批人ID","decision":"approved"}
```

## 6. 核对归档和回收

审批等待期间，Pod 释放，工作区 PVC 保留。批准后创建下一代 Pod，读回原卷并校验检查点。平台提交最终报告后回收 Pod；配置了 Jira 或 Confluence 时，等待相应回执后再回收 PVC。启用 `retain_workspace` 会保留工作区供审计，卷的底层保留行为还取决于 StorageClass 的 reclaimPolicy。

某个渠道达到重试上限时，在事故详情中点击「重新核对并投递」。Jira 创建结果不明确时按固定标签查找，Confluence 按空间和版本标题查找。可能已创建的对象会先核实归属。对一直无法查到的未知结果，值班人员可在相同位置按该标识补建后重新核对。已交付渠道的回执可在原事故中查到。

验收时用预发事件覆盖只读诊断、重复投递、快速批准、拒绝与超时、目标资源变化、指标不足及归档部分失败。记录预发环境的 PVC 挂载、镜像拉取和审批恢复时间。完整验收表见[闭环架构设计](../../docs/closed-loop-design.md)。
