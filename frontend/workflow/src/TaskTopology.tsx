import { useState } from "react";
import {
  Background,
  Controls,
  Handle,
  MarkerType,
  Position,
  ReactFlow,
  type Edge,
  type Node,
  type NodeProps,
} from "@xyflow/react";
import { icons } from "./NodePalette";
import { nodeStatusText } from "./WorkflowCard";
import {
  labels,
  recordField,
  mappingID,
  startID,
  type NodeResult,
  type RoundRecord,
  type WorkflowNode,
} from "./dsl";
import { readDocument } from "./layout";
import type { Task } from "./WorkflowTasks";

export function Fields({ values }: { values: Record<string, unknown> }) {
  return (
    <dl className="task-fields">
      {Object.entries(values).map(([name, value]) => (
        <div key={name}>
          <dt>{name}</dt>
          <dd>
            <pre>
              {typeof value === "string"
                ? value
                : JSON.stringify(value, null, 2)}
            </pre>
          </dd>
        </div>
      ))}
    </dl>
  );
}

function Transcript({ rounds }: { rounds: RoundRecord[] }) {
  return (
    <div className="trace-rounds">
      {rounds.map((r) => (
        <details key={r.round}>
          <summary>
            第 {r.round} 轮 · {r.statements.length} 位成员发言
          </summary>
          {r.statements.map((s) => (
            <section key={s.member}>
              <h5>{s.member}</h5>
              <p style={{ whiteSpace: "pre-wrap", overflowWrap: "anywhere" }}>
                {s.text}
              </p>
            </section>
          ))}
        </details>
      ))}
    </div>
  );
}

type DisplayStatus = keyof typeof nodeStatusText;
type TraceNode = Node<
  {
    node: WorkflowNode;
    status: DisplayStatus;
  },
  "trace"
>;

function TraceCard({ data, selected }: NodeProps<TraceNode>) {
  const { node, status } = data;
  const Icon = icons[node.type];
  return (
    <>
      <button
        type="button"
        className={"trace-card trace-" + status}
        aria-pressed={!!selected}
        aria-label={node.name + " · " + nodeStatusText[status]}
      >
        <span className={"trace-icon k-" + node.type}>
          <Icon size={20} />
        </span>
        <span>
          <strong>{node.name}</strong>
          <small>
            <i aria-hidden="true" />
            {nodeStatusText[status]}
          </small>
        </span>
      </button>
      {(["inputs", "outputs"] as const).map((side) =>
        node[side].map((f, index) => (
          <Handle
            key={side + f.name}
            id={f.name}
            type={side === "inputs" ? "target" : "source"}
            position={side === "inputs" ? Position.Left : Position.Right}
            isConnectable={false}
            style={{ top: ((index + 1) / (node[side].length + 1)) * 100 + "%" }}
            title={f.name + " · " + f.type}
          />
        )),
      )}
    </>
  );
}
const nodeTypes = { trace: TraceCard };
const fitOptions = { padding: 0.08, maxZoom: 1.15, minZoom: 0.04 };

function displayStatus(
  result: NodeResult | undefined,
  taskStatus: Task["status"],
): DisplayStatus {
  if (!result) return taskStatus === "running" ? "pending" : "unrecorded";
  // A process that stopped abruptly may have saved only its last running event.
  if (result.status === "running" && taskStatus !== "running")
    return "interrupted";
  return result.status;
}

export function TaskTopology({ task }: { task: Task }) {
  // TaskDetail is keyed by task ID. Its topology and coordinates stay fixed across progress polls.
  const [{ doc, edges, implicitStart }] = useState(() => {
    const doc = readDocument(task.definition);
    const edges: Edge[] = doc.edges.map((e) => ({
      id: mappingID(e),
      source: e.from,
      sourceHandle: e.output,
      target: e.to,
      targetHandle: e.input,
      markerEnd: { type: MarkerType.ArrowClosed },
      ariaLabel: e.from + "." + e.output + " → " + e.to + "." + e.input,
    }));
    return {
      doc,
      edges,
      implicitStart: !task.definition.nodes.some((n) => n.type === "start"),
    };
  });
  const [picked, pick] = useState<string | null>(null);
  const results = { ...task.results };
  if (implicitStart)
    results[startID] = {
      node: startID,
      status: "completed",
      inputs: task.inputs,
      output: task.inputs,
      rounds: 0,
    };
  // Follow execution until the user chooses a node, then retain their selection.
  const node =
    doc.nodes.find((n) => n.id === picked) ??
    doc.nodes.find((n) => results[n.id]?.status === "failed") ??
    doc.nodes.find(
      (n) => displayStatus(results[n.id], task.status) === "running",
    ) ??
    doc.nodes.find(
      (n) => n.type === "end" && results[n.id]?.status === "completed",
    ) ??
    doc.nodes.find((n) => results[n.id]?.status === "interrupted") ??
    doc.nodes[0];
  const nodes: TraceNode[] = doc.nodes.map((n) => ({
    id: n.id,
    type: "trace",
    position: n.position,
    selected: n.id === node.id,
    data: {
      node: n,
      status: displayStatus(results[n.id], task.status),
    },
  }));
  const result = results[node.id];
  const status = displayStatus(result, task.status);
  const inputs =
    result?.inputs ?? (node.type === "start" ? task.inputs : undefined);
  const unavailable =
    status === "skipped"
      ? "该分支已跳过"
      : status === "pending"
        ? "等待节点执行"
        : status === "not_run"
          ? "节点未执行"
          : status === "unrecorded"
            ? "没有节点执行记录"
            : "";
  return (
    <section className="task-topology" aria-label="本次运行拓扑">
      <div className="trace-heading">
        <h3>运行拓扑</h3>
        <small>
          {doc.name} · {doc.nodes.length} 个节点
        </small>
      </div>
      <div className="trace-canvas">
        <ReactFlow<TraceNode, Edge>
          colorMode="dark"
          nodes={nodes}
          edges={edges}
          nodeTypes={nodeTypes}
          fitView
          fitViewOptions={fitOptions}
          minZoom={0.04}
          maxZoom={2.5}
          nodesDraggable={false}
          nodesConnectable={false}
          nodesFocusable={false}
          edgesFocusable={false}
          edgesReconnectable={false}
          onNodeClick={(_, n) => pick(n.id)}
          elementsSelectable={false}
          deleteKeyCode={null}
          panOnDrag
          zoomOnDoubleClick={false}
          preventScrolling
        >
          <Background color="#35475d" gap={20} size={1} />
          <Controls
            position="bottom-left"
            showInteractive={false}
            fitViewOptions={fitOptions}
          />
        </ReactFlow>
      </div>
      <section className="trace-inspector" aria-label="节点详情">
        <div className="trace-heading">
          <div>
            <small>{labels[node.type]}节点</small>
            <h3>{node.name}</h3>
          </div>
          <label className="trace-select">
            选择节点
            <select value={node.id} onChange={(e) => pick(e.target.value)}>
              {nodes.map((n) => (
                <option key={n.id} value={n.id}>
                  {n.data.node.name} · {nodeStatusText[n.data.status]}
                </option>
              ))}
            </select>
          </label>
        </div>
        {(result?.error || status === "failed") && (
          <div className="task-error" role="alert">
            <strong>失败原因</strong>
            <p>{result?.error || "本次运行未记录节点错误详情。"}</p>
          </div>
        )}
        {status === "interrupted" && task.error && (
          <p className="task-error">任务结束原因：{task.error}</p>
        )}
        <div className="trace-io">
          <section>
            <h4>
              节点输入{" "}
              {result?.inputs_reconstructed && <small>从运行快照还原</small>}
            </h4>
            {inputs ? (
              <Fields values={inputs} />
            ) : (
              <small>{unavailable || "未记录可用的节点输入"}</small>
            )}
          </section>
          <section>
            <h4>节点输出</h4>
            {node.loop?.mode === "fixed" && result?.output ? (
              node.outputs.map((f) => {
                const value = result.output![f.name];
                if (
                  f.name === recordField(node) &&
                  f.type === "array" &&
                  Array.isArray(value)
                ) {
                  return (
                    <div key={f.name}>
                      <h5>{f.name}</h5>
                      <Transcript rounds={value} />
                    </div>
                  );
                }
                return <Fields key={f.name} values={{ [f.name]: value }} />;
              })
            ) : result?.output ? (
              <Fields values={result.output} />
            ) : (
              <small>
                {unavailable ||
                  (status === "running" ? "等待节点返回" : "没有产出有效输出")}
              </small>
            )}
          </section>
        </div>
        {!!result?.history?.length && (
          <section>
            <h4>逐轮记录</h4>
            <Transcript rounds={result.history} />
          </section>
        )}
        {!!result?.attempts?.length && (
          <div className="trace-rounds">
            <h4>复检记录</h4>
            {result.attempts.map((out, i) => (
              <details key={i}>
                <summary>
                  第 {i + 1} 轮 ·{" "}
                  {node.loop &&
                  node.loop.mode !== "fixed" &&
                  out[node.loop.until] === true
                    ? "通过"
                    : "打回"}
                </summary>
                {i > 0 && (
                  <>
                    <h5>上一轮反馈</h5>
                    <Fields values={result.attempts![i - 1]} />
                  </>
                )}
                <h5>本轮输出</h5>
                <Fields values={out} />
              </details>
            ))}
          </div>
        )}
      </section>
    </section>
  );
}
