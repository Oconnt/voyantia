import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
} from "react";
import { getBezierPath, Position } from "@xyflow/react";
import { type Mapping, type Transform, type Workflow } from "./dsl";
import {
  startGesture,
  resolveDrop,
  type Port,
  type PortGesture,
} from "./portGesture";

type Point = { x: number; y: number };
type PortBox = Port & Point & { row: DOMRect };
type Drag = {
  id: number;
  start: Point;
  origin: PortBox;
  action: PortGesture;
  ports: PortBox[];
  moved: boolean;
  capture: Element;
};
const snapRadius = 15; // CSS pixels, independent of canvas zoom.
const same = (p: Port, q: Port) =>
  p.node === q.node && p.side === q.side && p.field === q.field;
const contains = (r: DOMRect, x: number, y: number) =>
  x >= r.left && x <= r.right && y >= r.top && y <= r.bottom;

function measurePorts(surface: HTMLElement): PortBox[] {
  return Array.from(surface.querySelectorAll<HTMLElement>(".wf-port")).flatMap(
    (row) => {
      const handle = row.querySelector<HTMLElement>(".react-flow__handle");
      if (!handle) return [];
      const rect = handle.getBoundingClientRect();
      return [
        {
          node: row.dataset.node!,
          field: row.dataset.field!,
          side: row.classList.contains("in")
            ? ("target" as const)
            : ("source" as const),
          x: rect.left + rect.width / 2,
          y: rect.top + rect.height / 2,
          row: row.getBoundingClientRect(),
        },
      ];
    },
  );
}

function hit(ports: PortBox[], surface: HTMLElement, x: number, y: number) {
  if (!contains(surface.getBoundingClientRect(), x, y)) return;
  const element = document.elementFromPoint(x, y);
  if (
    !element ||
    !surface.contains(element) ||
    element.closest(".react-flow__panel,.wf-modes")
  )
    return;
  const row = element.closest<HTMLElement>(".wf-port");
  if (row)
    return ports.find(
      (p) =>
        p.node === row.dataset.node &&
        p.field === row.dataset.field &&
        p.side === (row.classList.contains("in") ? "target" : "source"),
    );
  let nearest: PortBox | undefined,
    distance = snapRadius;
  for (const p of ports) {
    const d = Math.hypot(p.x - x, p.y - y);
    if (d < distance) {
      nearest = p;
      distance = d;
    }
  }
  // An SVG wire can overlay the field label.
  return nearest ?? ports.find((p) => contains(p.row, x, y));
}

export function usePortDrag(
  doc: Workflow,
  transform: Transform,
  selected: string | undefined,
  disabled: boolean,
  connect: (edge: Mapping) => void,
  reconnect: (old: Mapping, next: Mapping) => void,
  report: (msg: string) => void,
) {
  const drag = useRef<Drag | null>(null),
    suppressClick = useRef(false);
  const [action, setAction] = useState<PortGesture | null>(null);
  const [preview, setPreview] = useState<{
    path: string;
    error: boolean;
  } | null>(null);
  const cancel = useCallback(() => {
    const current = drag.current;
    drag.current = null;
    if (current?.capture.hasPointerCapture(current.id))
      current.capture.releasePointerCapture(current.id);
    setPreview(null);
    setAction(null);
  }, []);
  useEffect(() => {
    const escape = (e: KeyboardEvent) => {
      if (e.key === "Escape" && drag.current) {
        suppressClick.current = true;
        cancel();
      }
    };
    window.addEventListener("keydown", escape);
    window.addEventListener("blur", cancel);
    window.addEventListener("resize", cancel);
    return () => {
      window.removeEventListener("keydown", escape);
      window.removeEventListener("blur", cancel);
      window.removeEventListener("resize", cancel);
    };
  }, [cancel]);
  useEffect(() => {
    cancel();
  }, [doc, disabled, cancel]);

  function down(e: ReactPointerEvent<HTMLDivElement>) {
    if (!e.isPrimary || e.button !== 0 || disabled || drag.current) return;
    suppressClick.current = false;
    const ports = measurePorts(e.currentTarget);
    const origin = hit(ports, e.currentTarget, e.clientX, e.clientY);
    if (!origin) return;
    // Own the gesture before the node dragger, the pan handler or an SVG edge takes it.
    e.preventDefault();
    e.stopPropagation();
    const capture = e.target as Element;
    drag.current = {
      capture,
      id: e.pointerId,
      start: { x: e.clientX, y: e.clientY },
      origin,
      ports,
      action: startGesture(doc, origin, selected),
      moved: false,
    };
    capture.setPointerCapture(e.pointerId);
  }
  function dropTarget(
    g: Drag,
    surface: HTMLElement,
    x: number,
    y: number,
  ): PortBox | string {
    const field = hit(g.ports, surface, x, y);
    if (field) return field;
    const element = document.elementFromPoint(x, y);
    const card =
      element &&
      surface.contains(element) &&
      element.closest<HTMLElement>(".wf-card");
    if (!card) return "请将连线拖到节点的输入或输出字段上";
    const side = g.action.original
      ? g.origin.side
      : g.origin.side === "source"
        ? "target"
        : "source";
    const cardPorts = g.ports.filter((p) => p.node === card.dataset.node);
    const preferred = cardPorts.filter((p) => p.side === side);
    const fields = preferred.length ? preferred : cardPorts;
    if (fields.length === 1) return fields[0];
    const possible = fields.filter(
      (p) => !("error" in resolveDrop(doc, g.action, p, transform)),
    );
    return possible.length === 1 ? possible[0] : "请拖到要连接的具体字段";
  }
  function move(e: ReactPointerEvent<HTMLDivElement>) {
    const g = drag.current;
    if (!g || e.pointerId !== g.id) return;
    if (
      !g.moved &&
      Math.hypot(e.clientX - g.start.x, e.clientY - g.start.y) < 3
    )
      return;
    if (!g.moved) {
      g.moved = true;
      setAction(g.action);
    }
    const drop = dropTarget(g, e.currentTarget, e.clientX, e.clientY);
    const dest = typeof drop === "string" ? undefined : drop;
    const old = g.action.original;
    let fixed = g.origin;
    // While moving one endpoint, draw the preview from the stationary endpoint.
    if (old && (!dest || dest.side === g.origin.side)) {
      const other = g.ports.find((p) =>
        g.origin.side === "target"
          ? p.side === "source" && p.node === old.from && p.field === old.output
          : p.side === "target" && p.node === old.to && p.field === old.input,
      );
      if (other) fixed = other;
    }
    const pointer = dest ?? { x: e.clientX, y: e.clientY };
    const [src, dst] =
      fixed.side === "source" ? [fixed, pointer] : [pointer, fixed];
    const r = e.currentTarget.getBoundingClientRect();
    const [path] = getBezierPath({
      sourceX: src.x - r.x,
      sourceY: src.y - r.y,
      sourcePosition: Position.Right,
      targetX: dst.x - r.x,
      targetY: dst.y - r.y,
      targetPosition: Position.Left,
    });
    setPreview({
      path,
      error: !!dest && "error" in resolveDrop(doc, g.action, dest, transform),
    });
  }
  function up(e: ReactPointerEvent<HTMLDivElement>) {
    const g = drag.current;
    if (!g || g.id !== e.pointerId) return;
    const moved =
      g.moved || Math.hypot(e.clientX - g.start.x, e.clientY - g.start.y) >= 3;
    suppressClick.current = moved;
    cancel();
    if (!moved || disabled) return;
    const dest = dropTarget(g, e.currentTarget, e.clientX, e.clientY);
    if (typeof dest === "string") {
      report(dest);
      return;
    }
    if (same(g.origin, dest)) return;
    const result = resolveDrop(doc, g.action, dest, transform);
    if ("error" in result) report(result.error);
    else if (result.original) reconnect(result.original, result.next);
    else connect(result.next);
  }
  const highlight = useCallback(
    (node: string, field: string, side: Port["side"]) => {
      if (!action || same(action.port, { node, field, side })) return null;
      const result = resolveDrop(doc, action, { node, field, side }, transform);
      return "error" in result ? result.error : "";
    },
    [action, doc, transform],
  );
  return {
    handlers: {
      onPointerDownCapture: down,
      onPointerMoveCapture: move,
      onPointerUpCapture: up,
      onPointerCancel: (e: ReactPointerEvent) => {
        if (e.pointerId === drag.current?.id) cancel();
      },
      onLostPointerCapture: (e: ReactPointerEvent) => {
        if (
          e.pointerId === drag.current?.id &&
          e.target === drag.current.capture
        )
          cancel();
      },
      onClickCapture: (e: React.MouseEvent) => {
        if (suppressClick.current) {
          e.preventDefault();
          e.stopPropagation();
          suppressClick.current = false;
        }
      },
      onMouseDownCapture: (e: React.MouseEvent) => {
        if (drag.current) e.stopPropagation();
      },
      onTouchStartCapture: (e: React.TouchEvent) => {
        if (drag.current) e.stopPropagation();
      },
      onWheelCapture: (e: React.WheelEvent) => {
        if (drag.current) e.stopPropagation();
      },
    },
    highlight: action ? highlight : null,
    overlay: preview && (
      <svg className="wf-port-preview" aria-hidden="true">
        <path
          d={preview.path}
          className={preview.error ? "invalid" : undefined}
        />
      </svg>
    ),
  };
}
