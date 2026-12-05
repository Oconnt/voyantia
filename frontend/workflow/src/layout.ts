import dagre from "@dagrejs/dagre";
import { makeNode, type StoredWorkflow, type Workflow } from "./dsl";

export function autoLayout(doc: Workflow): Workflow {
  const graph = new dagre.graphlib.Graph()
    .setGraph({
      rankdir: "LR",
      ranksep: 90,
      nodesep: 55,
      marginx: 30,
      marginy: 30,
    })
    .setDefaultEdgeLabel(() => ({}));
  for (const n of doc.nodes)
    graph.setNode(n.id, {
      width: 248,
      height: 110 + Math.max(n.inputs.length, n.outputs.length) * 27,
    });
  for (const e of doc.edges) graph.setEdge(e.from, e.to);
  dagre.layout(graph);
  return {
    ...doc,
    nodes: doc.nodes.map((n) => {
      const { x, y, width, height } = graph.node(n.id);
      return {
        ...n,
        position: {
          x: Math.round(x - width / 2),
          y: Math.round(y - height / 2),
        },
      };
    }),
  };
}
export function readDocument(raw: StoredWorkflow): Workflow {
  const nodes = raw.nodes.map(
    (n) =>
      ({
        ...n,
        inputs: n.inputs || [],
        outputs: n.outputs || [],
        type: n.type ?? (n.loop ? "loop" : "agent"),
        position: n.position ?? { x: 0, y: 0 },
      }) as Workflow["nodes"][number],
  );
  if (!nodes.some((n) => n.type === "start"))
    nodes.unshift(makeNode("start", { x: 0, y: 0 }));
  const doc: Workflow = { ...raw, version: 2, nodes, edges: raw.edges || [] };
  return raw.version === 2 && raw.nodes.every((n) => n.position)
    ? doc
    : autoLayout(doc);
}
