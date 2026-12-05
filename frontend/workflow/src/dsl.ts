export const fieldTypes = [
  "string",
  "number",
  "boolean",
  "object",
  "array",
  "string[]",
] as const;
export type FieldType = (typeof fieldTypes)[number];
export type NodeKind = "start" | "end" | "agent" | "branch" | "loop";
export type Transform = "identity" | "trim" | "parse" | "stringify";
export interface Field {
  name: string;
  type: FieldType;
}
export interface Position {
  x: number;
  y: number;
}
export interface LoopMember {
  name: string;
  role: string;
  agent?: string;
  peer?: string;
}
export interface FixedLoop {
  mode: "fixed";
  max_rounds: number;
  members: LoopMember[];
  record_field?: string;
  output_member?: string;
}
export function recordField(node: WorkflowNode): string {
  if (node.loop?.mode !== "fixed") return "";
  if (node.loop.record_field !== undefined) return node.loop.record_field;
  return node.outputs.some(
    (f) =>
      f.name === "transcript" && (f.type === "array" || f.type === "string"),
  )
    ? "transcript"
    : "";
}
export interface RoundRecord {
  round: number;
  statements: { member: string; text: string }[];
}
export interface WorkflowNode {
  id: string;
  type: NodeKind;
  position: Position;
  name: string;
  role: string;
  agent?: string;
  peer?: string;
  inputs: Field[];
  outputs: Field[];
  loop?: FixedLoop | { mode?: "until"; until: string; max_rounds: number };
}
export interface Mapping {
  from: string;
  output: string;
  to: string;
  input: string;
  transform?: Transform;
}
export interface Workflow {
  version: 2;
  name: string;
  description: string;
  nodes: WorkflowNode[];
  edges: Mapping[];
}
export type StoredWorkflow = Omit<Workflow, "version" | "nodes"> & {
  version?: number;
  nodes: (Omit<WorkflowNode, "type" | "position"> &
    Partial<Pick<WorkflowNode, "type" | "position">>)[];
};
export interface WorkflowPreview {
  nodes: { kind: NodeKind; position?: Position }[];
  links: [number, number][] | null;
}
export interface Catalog {
  revision: number;
  agents: Record<string, string>;
  peers: string[] | null;
  definition?: StoredWorkflow;
  items?: {
    id: string;
    name: string;
    description: string;
    nodes: number;
    edges: number;
    running: boolean;
    preview: WorkflowPreview;
  }[];
}
export interface NodeResult {
  error?: string;
  inputs?: Record<string, unknown>;
  inputs_reconstructed?: boolean;
  node: string;
  rounds: number;
  status:
    "running" | "completed" | "skipped" | "failed" | "interrupted" | "not_run";
  output: Record<string, unknown> | null;
  attempts?: Record<string, unknown>[];
  history?: RoundRecord[];
}
export type Results = Record<string, NodeResult>;
export const startID = "$input";
export const labels: Record<NodeKind, string> = {
  start: "开始",
  end: "结束",
  agent: "Agent",
  branch: "条件分支",
  loop: "循环复检",
};
export const mappingID = (e: Mapping) =>
  JSON.stringify([e.from, e.output, e.to, e.input]);
export function accepts(
  src: FieldType,
  dst: FieldType,
  rule: Transform = "identity",
) {
  switch (rule) {
    case "identity":
      return src === dst;
    case "trim":
      return src === "string" && dst === "string";
    case "parse":
      return src === "string" && dst !== "string";
    case "stringify":
      return src !== "string" && dst === "string";
  }
}
export function canMergeInput(node: WorkflowNode | undefined, field: string) {
  if (node?.type !== "agent" && node?.type !== "loop") return false;
  const kind = node.inputs.find((f) => f.name === field)?.type;
  return kind === "string" || kind === "array" || kind === "string[]";
}
export function validSources(
  nodes: WorkflowNode[],
  node: WorkflowNode | undefined,
  field: string,
  edges: Mapping[],
) {
  if (edges.length <= 1 || canMergeInput(node, field)) return true;
  if (node?.type !== "end" || edges.length !== 2) return false;
  const [a, b] = edges;
  return (
    a.from === b.from &&
    nodes.some((n) => n.id === a.from && n.type === "branch") &&
    new Set([a.output, b.output]).size === 2 &&
    [a.output, b.output].every((p) => p === "yes" || p === "no")
  );
}
export function mappingError(doc: Workflow, edge: Mapping, ignore?: string) {
  const src = doc.nodes
    .find((n) => n.id === edge.from)
    ?.outputs.find((f) => f.name === edge.output);
  const target = doc.nodes.find((n) => n.id === edge.to);
  const dst = target?.inputs.find((f) => f.name === edge.input);
  if (!src || !dst) return "请选择两个有效端口";
  if (!accepts(src.type, dst.type, edge.transform)) return "端口类型不兼容";
  const rest = doc.edges.filter((e) => mappingID(e) !== ignore);
  const incoming = rest.filter(
    (e) => e.to === edge.to && e.input === edge.input,
  );
  if (incoming.some((e) => e.from === edge.from && e.output === edge.output))
    return "此输出已连接到该输入";
  if (!validSources(doc.nodes, target, edge.input, [...incoming, edge]))
    return "此输入已有来源";
  const queue = [edge.to],
    seen = new Set<string>();
  while (queue.length) {
    const current = queue.pop()!;
    if (current === edge.from) return "连线会形成环，请使用循环复检节点";
    if (seen.has(current)) continue;
    seen.add(current);
    for (const e of rest) if (e.from === current) queue.push(e.to);
  }
  return "";
}
export function makeNode(
  type: NodeKind,
  position: Position,
  agent = "",
  name = labels[type],
): WorkflowNode {
  const text: Field = { name: "text", type: "string" };
  const id =
    type === "start"
      ? startID
      : "n_" +
        Array.from(crypto.getRandomValues(new Uint8Array(8)), (v) =>
          v.toString(16).padStart(2, "0"),
        ).join("");
  const node: WorkflowNode = {
    id,
    type,
    position,
    name,
    role: "",
    inputs: [{ ...text }],
    outputs: [{ ...text }],
  };
  if (type === "start") node.inputs = [];
  if (type === "end") node.outputs = [];
  if (type === "agent" || type === "loop") node.agent = agent;
  if (type === "loop") {
    node.outputs.push({ name: "verified", type: "boolean" });
    node.loop = { until: "verified", max_rounds: 3 };
  }
  if (type === "branch") {
    node.inputs = [
      { name: "condition", type: "boolean" },
      { name: "value", type: "string" },
    ];
    node.outputs = [
      { name: "yes", type: "string" },
      { name: "no", type: "string" },
    ];
  }
  return node;
}
export function newDocument(): Workflow {
  const start = makeNode("start", { x: 0, y: 0 }),
    end = makeNode("end", { x: 360, y: 0 });
  return {
    version: 2,
    name: "未命名工作流",
    description: "",
    nodes: [start, end],
    edges: [{ from: start.id, output: "text", to: end.id, input: "text" }],
  };
}
