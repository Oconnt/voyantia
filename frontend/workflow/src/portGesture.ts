import {
  mappingError,
  mappingID,
  validSources,
  type Mapping,
  type Transform,
  type Workflow,
} from "./dsl.ts";

export interface Port {
  node: string;
  field: string;
  side: "source" | "target";
}

export interface PortGesture {
  port: Port;
  // Shared endpoints need an explicit selection to move a particular wire.
  original?: Mapping;
}

export function startGesture(
  doc: Workflow,
  port: Port,
  selectedID?: string,
): PortGesture {
  const attached = doc.edges.filter((e) =>
    port.side === "target"
      ? e.to === port.node && e.input === port.field
      : e.from === port.node && e.output === port.field,
  );
  return {
    port,
    original:
      attached.length === 1
        ? attached[0]
        : attached.find((e) => mappingID(e) === selectedID),
  };
}

export type PortDrop =
  { error: string } | { next: Mapping; original?: Mapping };

export function resolveDrop(
  doc: Workflow,
  { port, original }: PortGesture,
  dest: Port,
  transform: Transform,
): PortDrop {
  let source = port,
    target = dest;
  if (port.side === dest.side) {
    if (!original)
      return {
        error: "请先选中要移动的连线，再拖动端点",
      };
    if (port.side === "target")
      source = { side: "source", node: original.from, field: original.output };
    else {
      source = dest;
      target = { side: "target", node: original.to, field: original.input };
    }
  } else if (port.side === "target") {
    source = dest;
    target = port;
  }
  const next: Mapping = {
    from: source.node,
    output: source.field,
    to: target.node,
    input: target.field,
  };
  if (port.side === "source" && dest.side === "target") {
    const targetNode = doc.nodes.find((n) => n.id === dest.node);
    const incoming = doc.edges.filter(
      (e) => e.to === dest.node && e.input === dest.field,
    );
    // Replace a single occupied port, append where supported. A shared
    // terminal must never lose an arbitrary wire on an ambiguous drop.
    original =
      incoming.length === 1 &&
      !validSources(doc.nodes, targetNode, dest.field, [...incoming, next])
        ? incoming[0]
        : undefined;
  }
  const rule = original ? original.transform : transform;
  if (rule && (original || rule !== "identity")) next.transform = rule;
  const error = mappingError(doc, next, original && mappingID(original));
  return error ? { error } : { next, original };
}
