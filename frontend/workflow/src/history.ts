import { useReducer } from "react";
import type { Workflow } from "./dsl";
type State = { past: Workflow[]; doc: Workflow; future: Workflow[] };
type Action =
  | { type: "undo" | "redo" }
  | { type: "change"; update: (d: Workflow) => Workflow };
function reduce(s: State, a: Action): State {
  if (a.type === "change") {
    const doc = a.update(s.doc);
    return doc === s.doc
      ? s
      : { past: [...s.past.slice(-79), s.doc], doc, future: [] };
  }
  if (a.type === "undo" && s.past.length)
    return {
      doc: s.past.at(-1)!,
      past: s.past.slice(0, -1),
      future: [s.doc, ...s.future],
    };
  if (a.type === "redo" && s.future.length)
    return {
      doc: s.future[0],
      past: [...s.past, s.doc],
      future: s.future.slice(1),
    };
  return s;
}
export function useHistory(doc: Workflow) {
  return useReducer(reduce, { past: [], doc, future: [] });
}
