import { useCallback, useEffect, useRef, useState } from "react";
import {
  ReactFlow,
  Background,
  MiniMap,
  Controls,
  MarkerType,
  SelectionMode,
  useEdgesState,
  useNodesState,
  useReactFlow,
  useNodesInitialized,
  type Connection,
  type Edge,
  type NodeChange,
} from "@xyflow/react";
import { usePortDrag } from "./usePortDrag";
import { Hand, MousePointer2 } from "lucide-react";
import { WorkflowCard, ConnectionContext, type CardNode } from "./WorkflowCard";
import { NodePalette, type PaletteItem } from "./NodePalette";
import {
  labels,
  mappingID,
  mappingError,
  type Workflow,
  type Mapping,
  type Position,
  type Results,
  type Catalog,
  type Transform,
} from "./dsl";
const nodeTypes = { card: WorkflowCard };
export type Selection =
  { kind: "node" | "edge"; id: string } | { kind: "settings" } | null;
interface Props {
  doc: Workflow;
  catalog: Catalog;
  results: Results;
  fitToken: number;
  disabled: boolean;
  inspectedEdge?: string;
  select: (s: Selection) => void;
  add: (item: PaletteItem, p: Position) => void;
  connect: (e: Mapping) => void;
  reconnect: (old: Mapping, next: Mapping) => void;
  move: (positions: Map<string, Position>) => void;
  remove: (nodes: string[], edges: string[]) => void;
  report: (msg: string) => void;
}
export function FlowCanvas({
  doc,
  catalog,
  results,
  fitToken,
  disabled,
  inspectedEdge,
  select,
  add,
  move,
  connect,
  reconnect,
  remove,
  report,
}: Props) {
  const flow = useReactFlow<CardNode, Edge>(),
    initialized = useNodesInitialized();
  const surface = useRef<HTMLDivElement>(null),
    fitted = useRef(-1);
  const [collapsed, collapse] = useState(() => window.innerWidth < 900);
  const [marquee, setMarquee] = useState(false);
  const [transform, setTransform] = useState<Transform>("identity");
  const [nodes, setNodes, onNodes] = useNodesState<CardNode>([]),
    [edges, setEdges, onEdges] = useEdgesState<Edge>([]);
  const selectedEdges = edges.filter((e) => e.selected);
  const portDrag = usePortDrag(
    doc,
    transform,
    inspectedEdge ??
      (selectedEdges.length === 1 ? selectedEdges[0].id : undefined),
    disabled,
    connect,
    reconnect,
    report,
  );
  useEffect(() => {
    setNodes((old) => {
      const byId = new Map(old.map((n) => [n.id, n]));
      const names = new Map(doc.nodes.map((n) => [n.id, n.name]));
      return doc.nodes.map((n) => ({
        ...byId.get(n.id),
        id: n.id,
        type: "card",
        position: n.position,
        ariaLabel: n.name + " · " + labels[n.type],
        data: {
          node: n,
          incoming: doc.edges
            .filter((e) => e.to === n.id)
            .map((e) => ({
              field: e.input,
              source: (names.get(e.from) ?? e.from) + "." + e.output,
            })),
          target: n.peer
            ? "A2A / " + n.peer
            : n.agent
              ? catalog.agents[n.agent] ||
                "目标不可用"
              : "",
          status: results[n.id]?.status,
        },
      }));
    });
    setEdges((old) => {
      const selected = new Set(old.filter((e) => e.selected).map((e) => e.id));
      return doc.edges.map((e) => ({
        id: mappingID(e),
        selected: selected.has(mappingID(e)) || inspectedEdge === mappingID(e),
        source: e.from,
        sourceHandle: e.output,
        target: e.to,
        targetHandle: e.input,
        type: "default",
        interactionWidth: 22,
        zIndex: 1,
        markerEnd: { type: MarkerType.ArrowClosed },
        ariaLabel: e.output + " → " + e.input,
        label:
          e.transform && e.transform !== "identity" ? e.transform : undefined,
      }));
    });
  }, [doc, catalog, results, inspectedEdge, setNodes, setEdges]);
  useEffect(() => {
    if (!initialized || fitted.current === fitToken) return;
    const frame = requestAnimationFrame(() => {
      void flow.fitView({ padding: 0.26, maxZoom: 1, duration: 150 });
      fitted.current = fitToken;
    });
    return () => cancelAnimationFrame(frame);
  }, [flow, initialized, fitToken]);
  function dropItem(item: PaletteItem, x: number, y: number) {
    if (
      disabled ||
      !(item.kind in labels) ||
      (item.agent && !Object.hasOwn(catalog.agents, item.agent))
    )
      return;
    const rect = surface.current?.getBoundingClientRect();
    if (
      !rect ||
      x < rect.left ||
      x > rect.right ||
      y < rect.top ||
      y > rect.bottom
    )
      return;
    add(item, flow.screenToFlowPosition({ x, y }));
  }
  function addAtCenter(item: PaletteItem) {
    const box = surface.current!.getBoundingClientRect();
    dropItem(
      item,
      box.x + box.width * 0.43,
      box.y + box.height * 0.44 + (doc.nodes.length % 4) * 22,
    );
  }
  function updateNodes(changes: NodeChange<CardNode>[]) {
    onNodes(changes);
    const positions = new Map<string, Position>();
    for (const change of changes)
      if (change.type === "position" && !change.dragging && change.position)
        positions.set(change.id, change.position);
    if (positions.size && !disabled) move(positions);
  }
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (
        disabled ||
        (e.target instanceof Element &&
          e.target.closest("input,textarea,select,[contenteditable=true]"))
      )
        return;
      if (e.key !== "Delete" && e.key !== "Backspace") return;
      const ids = flow
          .getNodes()
          .filter((n) => n.selected)
          .map((n) => n.id),
        links = flow
          .getEdges()
          .filter((n) => n.selected)
          .map((n) => n.id);
      if (ids.length || links.length) {
        e.preventDefault();
        remove(ids, links);
      }
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, [disabled, flow, remove]);
  const mapping = useCallback(
    (c: Connection | Edge): Mapping => ({
      from: c.source,
      output: c.sourceHandle ?? "",
      to: c.target,
      input: c.targetHandle ?? "",
      transform: transform === "identity" ? undefined : transform,
    }),
    [transform],
  );
  return (
    <>
      <NodePalette
        agents={catalog.agents}
        hasStart={doc.nodes.some((n) => n.type === "start")}
        collapsed={collapsed}
        toggle={() => collapse(!collapsed)}
        add={addAtCenter}
        drop={dropItem}
      />
      <div ref={surface} className="wf-surface" {...portDrag.handlers}>
        <ConnectionContext.Provider value={portDrag.highlight}>
          <ReactFlow<CardNode, Edge>
            colorMode="dark"
            nodes={nodes}
            edges={edges}
            nodeTypes={nodeTypes}
            onNodesChange={updateNodes}
            onEdgesChange={onEdges}
            onConnect={(c) => {
              if (disabled) return;
              const e = mapping(c);
              const reason = mappingError(doc, e);
              if (reason) report(reason);
              else connect(e);
            }}
            isValidConnection={(c) =>
              !disabled && !mappingError(doc, mapping(c))
            }
            nodesDraggable={!disabled}
            nodesConnectable={!disabled}
            edgesReconnectable={false}
            elevateEdgesOnSelect
            elevateNodesOnSelect={false}
            deleteKeyCode={null}
            onNodeClick={(e, n) => {
              if (!e.shiftKey && !e.metaKey && !e.ctrlKey)
                select({ kind: "node", id: n.id });
            }}
            onEdgeClick={(_, e) => select({ kind: "edge", id: e.id })}
            onPaneClick={() => select(null)}
            minZoom={0.12}
            maxZoom={3}
            selectionKeyCode="Shift"
            multiSelectionKeyCode={["Meta", "Control"]}
            panActivationKeyCode="Space"
            panOnDrag={marquee ? [1, 2] : true}
            selectionOnDrag={marquee}
            selectionMode={SelectionMode.Partial}
            zoomOnScroll
            zoomOnPinch
            panOnScroll={false}
            attributionPosition="top-right"
            nodesFocusable
            edgesFocusable
          >
            <Background gap={19} size={1} color="#35475d" />
            <MiniMap
              position="bottom-right"
              pannable
              zoomable
              nodeColor={(n) =>
                ({
                  agent: "#9b93dd",
                  start: "#75be9f",
                  end: "#e5a18a",
                  branch: "#d5af64",
                  loop: "#75a4cf",
                })[(n as CardNode).data.node.type]
              }
              maskColor="rgba(5,12,24,.65)"
            />
            <Controls position="bottom-right" showInteractive={false} />
          </ReactFlow>
        </ConnectionContext.Provider>
        {portDrag.overlay}
        <div className="wf-modes">
          <button
            title="平移画布（空格）"
            aria-label="平移画布"
            aria-pressed={!marquee}
            onClick={() => setMarquee(false)}
          >
            <Hand size={15} />
          </button>
          <button
            title="框选节点（Shift 拖动）"
            aria-label="框选节点"
            aria-pressed={marquee}
            onClick={() => setMarquee(true)}
          >
            <MousePointer2 size={15} />
          </button>
          <select
            aria-label="新连线的字段转换"
            title="新连线的字段转换"
            value={transform}
            onChange={(e) => setTransform(e.target.value as Transform)}
          >
            <option value="identity">同类型直连</option>
            <option value="parse">解析 JSON</option>
            <option value="stringify">转为字符串</option>
            <option value="trim">去除空白</option>
          </select>
        </div>
      </div>
    </>
  );
}
