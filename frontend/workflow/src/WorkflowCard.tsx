import { createContext, useContext, useLayoutEffect } from "react";
import {
  Handle,
  Position,
  useUpdateNodeInternals,
  type Node,
  type NodeProps,
} from "@xyflow/react";
import { icons } from "./NodePalette";
import { labels, type WorkflowNode, type NodeResult } from "./dsl";
export interface CardData extends Record<string, unknown> {
  node: WorkflowNode;
  target: string;
  incoming: { field: string; source: string }[];
  status?: NodeResult["status"];
}
export type CardNode = Node<CardData, "card">;
export const ConnectionContext = createContext<
  | ((id: string, field: string, side: "source" | "target") => string | null)
  | null
>(null);
export const nodeStatusText = {
  pending: "待运行",
  not_run: "未执行",
  unrecorded: "无执行记录",
  interrupted: "已中断",
  running: "运行中",
  completed: "已完成",
  skipped: "已跳过",
  failed: "失败",
};
export function WorkflowCard({ id, data, selected }: NodeProps<CardNode>) {
  const n = data.node,
    Icon = icons[n.type],
    test = useContext(ConnectionContext),
    update = useUpdateNodeInternals();
  const ports = JSON.stringify([n.inputs, n.outputs]);
  useLayoutEffect(() => {
    update(id);
  }, [id, ports, update]);
  const summary =
    n.role ||
    {
      start: "接收本次运行的业务输入",
      end: "返回此分支的工作流输出",
      branch: "根据 condition 分发 value",
      loop:
        n.loop?.mode === "fixed"
          ? "全员完成本轮后进入下一轮"
          : "按条件复检，最多 " + (n.loop?.max_rounds ?? 3) + " 轮",
      agent: "点击配置节点角色与任务",
    }[n.type];
  return (
    <div
      data-node={id}
      className={"wf-card k-" + n.type + (selected ? " picked" : "")}
    >
      <div className="wf-card-head">
        <span className={"wf-icon k-" + n.type}>
          <Icon size={17} />
        </span>
        <strong>{n.name || labels[n.type]}</strong>
        <span className={"wf-status " + (data.status || "")}>
          {data.status ? nodeStatusText[data.status] : "待运行"}
        </span>
      </div>
      {data.target && <div className="wf-target">{data.target}</div>}
      {n.loop?.mode === "fixed" && (
        <div className="wf-target">
          {n.loop.members.map((m) => m.name).join("、")} · 并行{" "}
          {n.loop.max_rounds} 轮
        </div>
      )}
      <p>{summary}</p>
      <div className="wf-ports">
        {(["inputs", "outputs"] as const).map((side) => (
          <div key={side}>
            {n[side].map((f, i) => {
              const input = side === "inputs",
                sources = input
                  ? data.incoming.filter((p) => p.field === f.name)
                  : [],
                reason =
                  test?.(id, f.name, input ? "target" : "source") ?? null;
              return (
                <div
                  key={i}
                  data-node={id}
                  data-field={f.name}
                  className={"wf-port " + (input ? "in" : "out")}
                  title={
                    reason ||
                    (sources.length
                      ? sources.map((p) => p.source).join("、")
                      : f.name + " · " + f.type)
                  }
                >
                  <Handle
                    type={input ? "target" : "source"}
                    position={input ? Position.Left : Position.Right}
                    id={f.name}
                    isConnectableStart={!input}
                    className={
                      reason === null ? "" : reason ? "reject" : "accept"
                    }
                    aria-label={
                      (input ? "输入 " : "输出 ") + f.name + " " + f.type
                    }
                  />
                  <span>{f.name}</span>
                  <small>{f.type}</small>
                  {sources.length > 1 && (
                    <small className="wf-source-count">
                      {sources.length} 路
                    </small>
                  )}
                </div>
              );
            })}
          </div>
        ))}
      </div>
    </div>
  );
}
