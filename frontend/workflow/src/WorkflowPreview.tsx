import dagre from "@dagrejs/dagre";
import { memo } from "react";
import { Bot, GitBranch, LogOut, Play, Repeat2 } from "lucide-react";
import type { Position, WorkflowPreview as Preview } from "./dsl";

const symbols = { agent: Bot, branch: GitBranch, end: LogOut, loop: Repeat2, start: Play };

function positions(graph: Preview): Position[] {
  if (graph.nodes.every((n) => n.position)) return graph.nodes.map((n) => n.position!);
  const layout = new dagre.graphlib.Graph().setGraph({ rankdir: "LR" }).setDefaultEdgeLabel(() => ({}));
  graph.nodes.forEach((_, i) => layout.setNode(String(i), { width: 24, height: 24 }));
  for (const [a, b] of graph.links || []) layout.setEdge(String(a), String(b));
  dagre.layout(layout);
  return graph.nodes.map((_, i) => layout.node(String(i)));
}

export const WorkflowPreview = memo(function WorkflowPreview({ graph }: { graph: Preview }) {
  if (!graph.nodes?.length) return null;
  const raw = positions(graph);
  const xs = raw.map((p) => p.x), ys = raw.map((p) => p.y);
  const left = Math.min(...xs), top = Math.min(...ys);
  const width = Math.max(...xs) - left, height = Math.max(...ys) - top;
  const points = raw.map(({ x, y }) => ({
    x: width > 0 ? 13 + (x - left) / width * 216 : 121,
    y: height > 0 ? 15 + (y - top) / height * 81 : 55,
  }));
  const radius = raw.length > 12 ? 4.5 : 9;
  return (
    <svg className="flow-preview" viewBox="0 0 242 111" fill="none" aria-hidden="true">
      {(graph.links || []).map(([a, b]) => {
        const start = points[a], end = points[b], mid = (start.x + end.x) / 2;
        return <path key={a + "-" + b} className="preview-wire" d={`M ${start.x} ${start.y} C ${mid} ${start.y}, ${mid} ${end.y}, ${end.x} ${end.y}`} />;
      })}
      {graph.nodes.map(({ kind }, i) => {
        const { x, y } = points[i], Icon = symbols[kind] || Bot;
        return <g key={i} transform={`translate(${x},${y})`} className={"preview-node preview-" + kind}>
          <rect x={-radius} y={-radius} width={radius*2} height={radius*2} rx={radius*.34} />
          {radius > 5 && <Icon x={-5} y={-5} width={10} height={10} strokeWidth={2}/>}
        </g>;
      })}
    </svg>
  );
});
