import { test } from "node:test";
import assert from "node:assert/strict";
import { mappingID } from "../src/dsl.ts";
import { startGesture, resolveDrop } from "../src/portGesture.ts";
const text = { name: "text", type: "string" };
const nodes = ["start", "open", "end", "other"].map((id) => ({
  id,
  type: id === "end" ? "end" : id === "start" ? "start" : "agent",
  inputs: [text],
  outputs: [text],
}));
const wire = (from, to) => ({ from, output: "text", to, input: "text" });
const end = { ...wire("start", "end"), transform: "trim" },
  agent = wire("start", "open");
const doc = { nodes, edges: [end, agent] };
const at = (node, side) => ({ node, field: "text", side });
function drop(from, side, to, destSide, selected, graph = doc) {
  return resolveDrop(
    graph,
    startGesture(graph, at(from, side), selected),
    at(to, destSide),
    "identity",
  );
}
test("move the end by its field row; preserve transform and reject duplicate endpoints", () => {
  assert.deepEqual(drop("end", "target", "other", "target"), {
    original: end,
    next: { ...end, to: "other" },
  });
  assert.match(drop("end", "target", "open", "target").error, /已连接/);
});
test("drag a new output to an occupied input or drag that input to the new output", () => {
  const expected = { original: end, next: { ...end, from: "open" } };
  assert.deepEqual(drop("open", "source", "end", "target"), expected);
  assert.deepEqual(drop("end", "target", "open", "source"), expected);
});
test("shared outputs move only the selected edge; dragging to a free input adds a branch", () => {
  assert.match(drop("start", "source", "open", "source").error, /先选中/);
  assert.deepEqual(drop("start", "source", "open", "source", mappingID(end)), {
    original: end,
    next: { ...end, from: "open" },
  });
  assert.deepEqual(drop("start", "source", "other", "target"), {
    original: undefined,
    next: wire("start", "other"),
  });
});
test("for a single wire the source can be moved directly", () => {
  assert.deepEqual(
    drop("start", "source", "open", "source", undefined, {
      nodes,
      edges: [end],
    }),
    { original: end, next: { ...end, from: "open" } },
  );
});
test("changes still enforce port types and acyclicity", () => {
  const chain = { nodes, edges: [agent, wire("open", "end")] };
  assert.match(
    drop("end", "source", "open", "target", undefined, chain).error,
    /环/,
  );
  const typed = {
    ...doc,
    nodes: nodes.map((n) =>
      n.id === "other"
        ? { ...n, outputs: [{ name: "text", type: "boolean" }] }
        : n,
    ),
  };
  assert.match(
    drop("other", "source", "end", "target", undefined, typed).error,
    /类型/,
  );
});

test("dragging open and probe onto the same SRE field appends independent mappings", () => {
  const first = wire("start", "other"),
    d = { nodes, edges: [agent, first] };
  const add = drop("open", "source", "other", "target", undefined, d);
  assert.deepEqual(add, { next: wire("open", "other"), original: undefined });
  const graph = { nodes, edges: [...d.edges, add.next] };
  assert.match(
    drop("open", "source", "other", "target", undefined, graph).error,
    /已连接/,
  );
  assert.match(
    drop("other", "target", "end", "target", undefined, graph).error,
    /先选中/,
  );
  assert.deepEqual(
    drop("other", "target", "end", "target", mappingID(add.next), graph),
    { original: add.next, next: wire("open", "end") },
  );
  assert.match(
    drop("other", "source", "open", "target", undefined, graph).error,
    /环/,
  );
});

test("both complementary branch outputs can share End.text, independent of drag order", () => {
  const branch = {
    id: "route",
    type: "branch",
    inputs: [],
    outputs: ["yes", "no"].map((name) => ({ name, type: "string" })),
  };
  for (const [first, second] of [
    ["yes", "no"],
    ["no", "yes"],
  ]) {
    const edge = { ...wire("route", "end"), output: first };
    const graph = { nodes: [...nodes, branch], edges: [edge] };
    const port = { node: "route", field: second, side: "source" };
    const add = resolveDrop(
      graph,
      startGesture(graph, port),
      at("end", "target"),
      "identity",
    );
    assert.deepEqual(add, {
      original: undefined,
      next: { ...edge, output: second },
    });
    assert.match(
      drop("other", "source", "end", "target", undefined, {
        ...graph,
        edges: [edge, add.next],
      }).error,
      /来源/,
    );
  }
});
