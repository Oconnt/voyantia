import { useRef, useState } from "react";
import {
  ArrowRightToLine,
  Bot,
  ChevronLeft,
  GitBranch,
  GripVertical,
  ListFilter,
  PanelLeftOpen,
  Play,
  Repeat2,
  Search,
  X,
} from "lucide-react";
import { labels, type NodeKind } from "./dsl";
export const icons = {
  start: Play,
  end: ArrowRightToLine,
  agent: Bot,
  branch: GitBranch,
  loop: Repeat2,
};
export type PaletteItem = { kind: NodeKind; agent?: string };
interface Props {
  agents: Record<string, string>;
  hasStart: boolean;
  collapsed: boolean;
  toggle: () => void;
  add: (item: PaletteItem) => void;
  drop: (item: PaletteItem, x: number, y: number) => void;
}
export function NodePalette({
  agents,
  hasStart,
  collapsed,
  toggle,
  add,
  drop,
}: Props) {
  const [query, setQuery] = useState("");
  const gesture = useRef<{
    pointer: number;
    x: number;
    y: number;
    moved: boolean;
  } | null>(null);
  const ignoreClick = useRef(false);
  const [ghost, setGhost] = useState<{
    name: string;
    x: number;
    y: number;
  } | null>(null);
  if (collapsed)
    return (
      <div className="wf-rail">
        <button title="展开节点库" aria-label="展开节点库" onClick={toggle}>
          <PanelLeftOpen size={18} />
        </button>
      </div>
    );
  function tile(kind: NodeKind, name: string, agent?: string) {
    if (!name.toLowerCase().includes(query.toLowerCase())) return null;
    const item = { kind, agent },
      Icon = icons[kind],
      disabled = kind === "start" && hasStart;
    return (
      <button
        key={agent ? "agent/" + agent : kind}
        className="wf-tile"
        disabled={disabled}
        onPointerDown={(e) => {
          if (!e.isPrimary || e.button !== 0) return;
          gesture.current = {
            pointer: e.pointerId,
            x: e.clientX,
            y: e.clientY,
            moved: false,
          };
          ignoreClick.current = false;
          e.currentTarget.setPointerCapture(e.pointerId);
        }}
        onPointerMove={(e) => {
          const g = gesture.current;
          if (g?.pointer !== e.pointerId) return;
          if (Math.hypot(e.clientX - g.x, e.clientY - g.y) > 5) g.moved = true;
          if (g.moved) setGhost({ name, x: e.clientX, y: e.clientY });
        }}
        onPointerUp={(e) => {
          const g = gesture.current;
          if (g?.pointer !== e.pointerId) return;
          gesture.current = null;
          setGhost(null);
          if (g.moved || Math.hypot(e.clientX - g.x, e.clientY - g.y) > 5) {
            ignoreClick.current = true;
            drop(item, e.clientX, e.clientY);
          }
        }}
        onLostPointerCapture={() => {
          gesture.current = null;
          setGhost(null);
        }}
        onClick={(e) => {
          if (!ignoreClick.current || e.detail === 0) add(item);
          ignoreClick.current = false;
        }}
        title={disabled ? "画布已有开始节点" : "拖入画布，或点击添加 " + name}
      >
        <span className={"wf-icon k-" + kind}>
          <Icon size={17} />
        </span>
        <span>{name}</span>
        <GripVertical size={14} className="grip" />
      </button>
    );
  }
  return (
    <section className="wf-palette" aria-label="节点组件面板">
      <div className="wf-panel-title">
        <h2>
          <ListFilter size={17} />
          节点库
        </h2>
        <button onClick={toggle} aria-label="收起节点库">
          <ChevronLeft size={17} />
        </button>
      </div>
      <label className="wf-search">
        <Search size={14} />
        <input
          aria-label="搜索节点"
          placeholder="搜索节点或 Agent"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        {query && (
          <button aria-label="清空搜索" onClick={() => setQuery("")}>
            <X size={12} />
          </button>
        )}
      </label>
      <h3>流程控制</h3>
      {(["start", "end", "branch", "loop"] as const).map((k) =>
        tile(k, labels[k]),
      )}
      <h3>执行节点</h3>
      {tile("agent", "通用 Agent")}
      <h3>我的 Agent</h3>
      {Object.entries(agents).map(([key, name]) => tile("agent", name, key))}
      {!Object.keys(agents).length && (
        <a href="./#tab-overview">前往 Agent 管理</a>
      )}
      {ghost && (
        <span
          aria-hidden="true"
          className="wf-drag-preview"
          style={{ left: ghost.x + 10, top: ghost.y + 8 }}
        >
          {ghost.name}
        </span>
      )}
    </section>
  );
}
