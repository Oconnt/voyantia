import { useCallback, useEffect, useRef, useState } from "react";
import { ReactFlowProvider } from "@xyflow/react";
import {
  ArrowLeft,
  Check,
  GitPullRequestArrow,
  LayoutDashboard,
  List,
  Play,
  Redo2,
  Save,
  Settings2,
  Trash2,
  Undo2,
  Workflow as FlowIcon,
  X,
} from "lucide-react";
import { useHistory } from "./history";
import { autoLayout, readDocument } from "./layout";
import {
  accepts,
  validSources,
  labels,
  makeNode,
  mappingID,
  newDocument,
  type Catalog,
  type Mapping,
  type Position,
  type Results,
  type Workflow,
  type WorkflowNode,
} from "./dsl";
import { FlowCanvas, type Selection } from "./FlowCanvas";
import { type PaletteItem } from "./NodePalette";
import {
  EdgeDrawer,
  PropertyDrawer,
  Drawer,
  type Rename,
} from "./PropertyDrawer";
import { WorkflowTasks, type TaskEntry } from "./WorkflowTasks";
import { api, base } from "./api";

export function Editor({
  catalog,
  initialID,
}: {
  catalog: Catalog;
  initialID: string | null;
}) {
  const [initial] = useState(() =>
    catalog.definition ? readDocument(catalog.definition) : newDocument(),
  );
  const [state, dispatch] = useHistory(initial),
    { doc } = state;
  const [saved, setSaved] = useState<Workflow | null>(
      initialID ? initial : null,
    ),
    [id, setID] = useState(initialID),
    [revision, setRevision] = useState(catalog.revision);
  const [selection, select] = useState<Selection>(null),
    [results, setResults] = useState<Results>({}),
    [fitToken, fit] = useState(0);
  const [notice, report] = useState(""),
    [saving, setSaving] = useState(false),
    [taskView, setTaskView] = useState<TaskEntry | null>(null);
  const leaving = useRef(false);
  const dirty = doc !== saved,
    locked = saving || taskView !== null;
  const showTaskResults = useCallback(
    (task: { revision: number; results: Results }) => {
      setResults(!dirty && task.revision === revision ? task.results : {});
    },
    [dirty, revision],
  );
  const change = useCallback((update: (d: Workflow) => Workflow) => {
    dispatch({ type: "change", update });
    setResults({});
    report("");
  }, []);
  function undo(redo = false) {
    dispatch({ type: redo ? "redo" : "undo" });
    setResults({});
    report("");
  }
  useEffect(() => {
    function key(e: KeyboardEvent) {
      if (
        locked ||
        !(e.metaKey || e.ctrlKey) ||
        (e.target instanceof Element &&
          e.target.closest("input,textarea,select,[contenteditable=true]"))
      )
        return;
      if (e.key.toLowerCase() === "z" || e.key.toLowerCase() === "y") {
        e.preventDefault();
        undo(e.shiftKey || e.key.toLowerCase() === "y");
      }
    }
    const unload = (e: BeforeUnloadEvent) => {
      if (!leaving.current && dirty && (saved || state.past.length)) {
        e.preventDefault();
        e.returnValue = "";
      }
    };
    window.addEventListener("keydown", key);
    window.addEventListener("beforeunload", unload);
    return () => {
      window.removeEventListener("keydown", key);
      window.removeEventListener("beforeunload", unload);
    };
  }, [locked, dirty, saved, state.past.length]);
  const path = id ? base + "/" + encodeURIComponent(id) : base;
  async function save() {
    setSaving(true);
    try {
      const res = await api<{ id: string; revision: number }>(
        id ? "PUT" : "POST",
        path,
        { definition: doc, revision },
      );
      setID(res.id);
      setRevision(res.revision);
      setSaved(doc);
      report("工作流已保存");
      history.replaceState(
        null,
        "",
        "workflows.html?id=" + encodeURIComponent(res.id),
      );
    } catch (e) {
      report((e as Error).message);
    } finally {
      setSaving(false);
    }
  }
  async function deleteFlow() {
    if (!id || !confirm("删除工作流「" + doc.name + "」？")) return;
    setSaving(true);
    try {
      await api("DELETE", path, { revision });
      leaving.current = true;
      location.replace("workflows.html");
    } catch (e) {
      report((e as Error).message);
    } finally {
      setSaving(false);
    }
  }
  function add(item: PaletteItem, position: Position) {
    if (
      locked ||
      (item.kind === "start" && doc.nodes.some((n) => n.type === "start"))
    )
      return;
    const n = makeNode(
      item.kind,
      position,
      item.agent ?? "",
      item.agent ? catalog.agents[item.agent] : labels[item.kind],
    );
    change((d) => ({ ...d, nodes: [...d.nodes, n] }));
    select({ kind: "node", id: n.id });
  }
  const remove = useCallback(
    (ids: string[], edges: string[]) => {
      if (locked) return;
      change((d) => ({
        ...d,
        nodes: d.nodes.filter((n) => !ids.includes(n.id)),
        edges: d.edges.filter(
          (e) =>
            !ids.includes(e.from) &&
            !ids.includes(e.to) &&
            !edges.includes(mappingID(e)),
        ),
      }));
      select(null);
    },
    [locked, change],
  );
  function editNode(n: WorkflowNode, rename?: Rename) {
    const nodes = doc.nodes.map((old) => (old.id === n.id ? n : old));
    const edges = doc.edges
      .map((edge) => {
        if (
          rename?.side === "inputs" &&
          edge.to === n.id &&
          edge.input === rename.from
        )
          return { ...edge, input: rename.to };
        if (
          rename?.side === "outputs" &&
          edge.from === n.id &&
          edge.output === rename.from
        )
          return { ...edge, output: rename.to };
        return edge;
      })
      .filter((e) => {
        const src = nodes
          .find((n) => n.id === e.from)
          ?.outputs.find((f) => f.name === e.output);
        const dst = nodes
          .find((n) => n.id === e.to)
          ?.inputs.find((f) => f.name === e.input);
        return src && dst && accepts(src.type, dst.type, e.transform);
      });
    if (
      n.inputs.some(
        (f) =>
          !validSources(
            nodes,
            n,
            f.name,
            edges.filter((e) => e.to === n.id && e.input === f.name),
          ),
      )
    ) {
      report("该输入有多个来源，请先移除多余连线再更改类型");
      return;
    }
    change((d) => ({ ...d, nodes, edges }));
    if (edges.length !== doc.edges.length)
      report("已移除失效的端口连接，可撤销此修改");
  }
  function move(positions: Map<string, Position>) {
    if (
      !doc.nodes.some((n) => {
        const p = positions.get(n.id);
        return p && (n.position.x !== p.x || n.position.y !== p.y);
      })
    )
      return;
    change((d) => ({
      ...d,
      nodes: d.nodes.map((n) =>
        positions.has(n.id) ? { ...n, position: positions.get(n.id)! } : n,
      ),
    }));
  }
  function replaceMapping(old: Mapping, next: Mapping) {
    const oldID = mappingID(old);
    const nextID = mappingID(next);
    if (locked || (oldID === nextID && old.transform === next.transform))
      return;
    change((d) => ({
      ...d,
      edges: d.edges.map((e) => (mappingID(e) === oldID ? next : e)),
    }));
    select((s) =>
      s?.kind === "edge" && s.id === oldID ? { kind: "edge", id: nextID } : s,
    );
  }
  const node =
    selection?.kind === "node"
      ? doc.nodes.find((n) => n.id === selection.id)
      : undefined;
  const edge =
    selection?.kind === "edge"
      ? doc.edges.find((e) => mappingID(e) === selection.id)
      : undefined;
  const close = () => select(null);
  return (
    <div className="wf-app">
      <header className="wf-top">
        <a
          className="wf-back"
          href="workflows.html"
          aria-label="返回工作流列表"
        >
          <ArrowLeft size={18} />
        </a>
        <div className="wf-identity">
          <span className="wf-brandmark">
            <FlowIcon size={20} />
          </span>
          <div>
            <small>Voyantia / 工作流管理</small>
            <input
              aria-label="工作流名称"
              maxLength={80}
              disabled={locked}
              value={doc.name}
              onChange={(e) => change((d) => ({ ...d, name: e.target.value }))}
            />
          </div>
        </div>
        <span className="wf-save-state">
          {saved && !dirty ? (
            <>
              <Check size={12} />
              已保存
            </>
          ) : (
            "未保存"
          )}
        </span>
        <div className="wf-toolbar">
          <button
            title="撤销（Ctrl / ⌘ Z）"
            aria-label="撤销"
            disabled={!state.past.length || locked}
            onClick={() => undo()}
          >
            <Undo2 />
          </button>
          <button
            title="重做（Ctrl / ⌘ Shift Z）"
            aria-label="重做"
            disabled={!state.future.length || locked}
            onClick={() => undo(true)}
          >
            <Redo2 />
          </button>
          <span className="wf-separator" />
          <button
            title="自动布局"
            aria-label="自动布局"
            disabled={locked}
            onClick={() => {
              change(autoLayout);
              fit((i) => i + 1);
            }}
          >
            <LayoutDashboard />
            <span>自动布局</span>
          </button>
          <button
            title="工作流设置"
            aria-label="工作流设置"
            disabled={locked}
            onClick={() => select({ kind: "settings" })}
          >
            <Settings2 />
          </button>
          <button
            disabled={!id || dirty || saving}
            title={dirty ? "保存后运行" : "运行工作流"}
            aria-label="运行工作流"
            onClick={() => setTaskView("new")}
          >
            <Play />
            <span>运行</span>
          </button>
          <button
            disabled={!id}
            title="任务列表"
            aria-label="任务列表"
            onClick={() => setTaskView("list")}
          >
            <List />
            <span>任务列表</span>
          </button>
          <button
            className="wf-primary"
            disabled={!dirty || locked}
            onClick={save}
            aria-label="保存工作流"
          >
            <Save />
            <span>{saving ? "保存中" : "保存"}</span>
          </button>
        </div>
      </header>
      <div className="wf-workspace">
        <ReactFlowProvider>
          <FlowCanvas
            doc={doc}
            catalog={catalog}
            results={results}
            fitToken={fitToken}
            inspectedEdge={
              selection?.kind === "edge" ? selection.id : undefined
            }
            disabled={locked}
            select={(s) => {
              if (!locked) select(s);
            }}
            add={add}
            move={move}
            connect={(e) => change((d) => ({ ...d, edges: [...d.edges, e] }))}
            reconnect={replaceMapping}
            remove={remove}
            report={report}
          />
        </ReactFlowProvider>
        {node && !locked && (
          <PropertyDrawer
            node={node}
            catalog={catalog}
            update={editNode}
            remove={() => remove([node.id], [])}
            close={close}
          />
        )}
        {edge && !locked && (
          <EdgeDrawer
            key={mappingID(edge) + (edge.transform || "")}
            doc={doc}
            edge={edge}
            close={close}
            remove={() => remove([], [mappingID(edge)])}
            apply={(next) => replaceMapping(edge, next)}
          />
        )}
        {selection?.kind === "settings" && (
          <Drawer title="工作流设置" close={close}>
            <label>
              业务说明
              <textarea
                rows={4}
                maxLength={500}
                value={doc.description}
                disabled={locked}
                onChange={(e) =>
                  change((d) => ({ ...d, description: e.target.value }))
                }
              />
            </label>
            {id && (
              <button
                className="wf-danger"
                disabled={locked}
                onClick={deleteFlow}
              >
                <Trash2 size={14} />
                删除工作流
              </button>
            )}
          </Drawer>
        )}
      </div>
      {taskView && id && (
        <WorkflowTasks
          flowID={id}
          name={doc.name}
          entry={taskView}
          config={{ doc, revision }}
          allowRun={!dirty && !saving}
          onResults={showTaskResults}
          close={() => {
            setTaskView(null);
            setResults((old) =>
              Object.values(old).some((r) => r.status === "running") ? {} : old,
            );
          }}
        />
      )}
      <footer className="wf-footer">
        <span>
          <GitPullRequestArrow size={13} />
          {doc.nodes.length} 个节点 · {doc.edges.length} 条连接
        </span>
        <span>滚轮缩放 · 空格平移 · Shift 框选</span>
      </footer>
      {notice && (
        <div className="wf-notice" role="status">
          {notice}
          <button aria-label="关闭提示" onClick={() => report("")}>
            <X size={14} />
          </button>
        </div>
      )}
    </div>
  );
}
