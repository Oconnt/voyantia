# 工作流画布

React 和 React DOM 19.3.1、React Flow 12.12.1、Dagre 1.1.8、TypeScript 5.9.3 和 esbuild 0.27.7 均由 package-lock.json 锁定。运行 `npm ci && npm run build` 从 TypeScript 重新生成 `gateway/ui/workflow-dist`。生成资源随 Go 可执行文件分发，已有的 Go 和 Docker 构建入口可直接使用。

| 组件 | 职责 |
| --- | --- |
| Editor.tsx | 工作流名称、版本保存、撤销和重做、运行与状态 |
| FlowCanvas.tsx | React Flow 视口、拖放坐标、移动、框选、缩放、MiniMap、端口连线 |
| NodePalette.tsx | 控制节点、通用 Agent、已有 Agent |
| WorkflowCard.tsx | 自定义卡片、端口、类型和连接提示 |
| PropertyDrawer.tsx | 实时编辑节点、签名、目标和边上的字段转换 |
| WorkflowTasks.tsx | 运行弹窗、后台任务列表与单次执行结果 |
| layout.ts | Dagre 布局和旧定义的视图迁移 |
| dsl.ts | v2 契约、默认节点和静态连线校验 |

## HTTP 契约

定义通过 `POST /v1/dashboard/workflows` 创建，使用 `PUT /v1/dashboard/workflows/{id}` 修改。请求体为 `{"revision":1,"definition":{…}}`。同一入口的 GET 返回定义和最新 revision。版本冲突返回 409。对 `POST /v1/dashboard/workflows/{id}/run` 发送 `{"revision":2,"inputs":{"review":false,"event":{"service":"checkout"}}}` 可运行所附业务示例。旧调用方可继续传 text。同步调用方可通过该接口发送 `Accept: application/x-ndjson`，逐个接收节点的 running、completed、skipped 或 failed 状态以及最终结果。默认 JSON 响应保持兼容。返回的 results 以节点 ID 为键，包含状态、实际 Agent 调用轮数和输出。

画布和列表使用 `POST /v1/dashboard/workflows/{id}/tasks` 提交相同格式的输入。服务返回 HTTP 202 和任务 `id`。在该路径下，`GET` 分页返回任务摘要，可传 `status=running|finished` 和上一页的 `next` 作为 `before`。`GET /{task}` 返回该任务的输入、定义快照和节点结果，`POST /{task}/cancel` 单独取消本次运行。

Go 编译器在结构校验后检查端口名称、类型、重复连线及 DAG 环路。v2 的 agent 和 loop 节点允许多条边绑定同一 string、array 或 string[] 输入。每条边先执行自身的转换，再按 edges 顺序用两个换行符连接字符串，或按同一顺序拼接数组元素。其他字段保持单来源。一个节点的全部输入就绪后才运行，依赖未命中分支的节点标记为 skipped。按条件复检支持 2–8 轮，指定布尔输出为 true 时结束。固定轮数模式支持 1–20 轮及 1–4 个并行成员。每个成员接收相同的输入、当前轮次及完整的已完成轮次记录，返回 text。全员交稿后才提交本轮。可在输出签名中定义 1–8 个字段。选择一个 array 或 string 字段直接传出按轮次与成员顺序保存的完整记录。其余字段由输出整理成员在末轮后读取全部记录并按签名生成，额外调用一次。旧工作流继续使用 transcript 数组。任务保存提交时的工作流定义，历史输出按当次节点配置展示。 [JSON Schema](../../docs/workflow-v2.schema.json) · [完整实例](../../docs/workflow-v2.example.json) · [Go 数据结构](../../orchestration/workflow/graph.go)
