import { useEffect, useRef, useState } from "react";
import { ChevronLeft, ChevronRight, List, Play, Plus, X } from "lucide-react";
import { api, base } from "./api";
import { readDocument } from "./layout";
import type { Catalog, Results, StoredWorkflow, Workflow } from "./dsl";
import { Fields, TaskTopology } from "./TaskTopology";

type TaskStatus = "running" | "completed" | "failed" | "cancelled";
interface TaskSummary {
  id: string;
  status: TaskStatus;
  created_at: number;
  finished_at?: number;
}
export interface Task extends TaskSummary {
  inputs: Record<string, unknown>;
  definition: StoredWorkflow;
  revision: number;
  results: Results;
  error?: string;
}
type TaskPage = { items: TaskSummary[]; next?: number };
type RunConfig = { doc: Workflow; revision: number };
export type TaskEntry = "new" | "list";
type Screen = TaskEntry | { task: string };
const statusText = {
  running: "运行中",
  completed: "已完成",
  failed: "失败",
  cancelled: "已取消",
};
const date = new Intl.DateTimeFormat("zh-CN", {
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
  second: "2-digit",
  hour12: false,
});
function elapsed(t: TaskSummary) {
  const seconds = Math.max(
    0,
    ((t.finished_at ?? Date.now()) - t.created_at) / 1000,
  );
  return seconds < 60
    ? seconds.toFixed(1) + " 秒"
    : Math.floor(seconds / 60) + " 分 " + Math.floor(seconds % 60) + " 秒";
}

function Badge({ status }: { status: TaskStatus }) {
  return <span className={"task-badge " + status}>{statusText[status]}</span>;
}

// Poll serially. Aborting a GET on dismissal only stops observation of the task.
function useTaskFeed<T>(path: string, keepPolling: (data: T) => boolean) {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    const ctrl = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    async function load() {
      try {
        const next = await api<T>("GET", path, undefined, ctrl.signal);
        if (ctrl.signal.aborted) return;
        setData(next);
        setError("");
        if (!keepPolling(next)) return;
      } catch (e) {
        if (ctrl.signal.aborted) return;
        setError((e as Error).message);
      }
      timer = setTimeout(load, 1500);
    }
    setData(null);
    setError("");
    void load();
    return () => {
      ctrl.abort();
      clearTimeout(timer);
    };
  }, [path, keepPolling]);
  return { data, error };
}
const refreshList = () => true;
const refreshTask = (task: Task) => task.status === "running";

function TaskList({
  path,
  open,
}: {
  path: string;
  open: (id: string) => void;
}) {
  const [filter, setFilter] = useState("");
  const [cursors, setCursors] = useState<number[]>([]);
  const cursor = cursors.at(-1);
  const query = new URLSearchParams();
  if (filter) query.set("status", filter);
  if (cursor) query.set("before", String(cursor));
  const { data, error } = useTaskFeed<TaskPage>(
    path + "?" + query,
    refreshList,
  );
  return (
    <>
      <div className="task-filters" aria-label="筛选任务">
        {Object.entries({
          "": "全部",
          running: "运行中",
          finished: "已结束",
        }).map(([value, label]) => (
          <button
            key={value}
            aria-pressed={filter === value}
            onClick={() => {
              setFilter(value);
              setCursors([]);
            }}
          >
            {label}
          </button>
        ))}
      </div>
      {error && (
        <p role="alert" className="task-error">
          {error}
        </p>
      )}
      {!data && !error && <p role="status">正在读取任务…</p>}
      {data &&
        (data.items.length ? (
          <ul className="task-rows">
            {data.items.map((t) => (
              <li key={t.id}>
                <button className="task-row" onClick={() => open(t.id)}>
                  <span>
                    <strong>任务 {t.id.slice(0, 8)}</strong>
                    <small>
                      {date.format(t.created_at)} · {elapsed(t)}
                    </small>
                  </span>
                  <Badge status={t.status} />
                  <ChevronRight size={16} />
                </button>
              </li>
            ))}
          </ul>
        ) : (
          <p className="task-empty">
            {filter === "running"
              ? "当前没有运行中的任务。"
              : filter === "finished"
                ? "还没有已结束的任务。"
                : "还没有运行记录。"}
          </p>
        ))}
      {(cursor || data?.next) && (
        <div className="task-actions">
          <button
            disabled={!cursor}
            onClick={() => setCursors((c) => c.slice(0, -1))}
          >
            上一页
          </button>
          <button
            disabled={!data?.next}
            onClick={() => data?.next && setCursors((c) => [...c, data.next!])}
          >
            下一页
          </button>
        </div>
      )}
    </>
  );
}

function TaskForm({
  flowPath,
  supplied,
  submitted,
}: {
  flowPath: string;
  supplied?: RunConfig;
  submitted: (id: string) => void;
}) {
  const [config, setConfig] = useState(supplied);
  const [values, setValues] = useState<Record<string, string>>({});
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const sending = useRef(false);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  useEffect(() => {
    if (supplied) return;
    const ctrl = new AbortController();
    api<Catalog>("GET", flowPath, undefined, ctrl.signal)
      .then((c) => {
        if (!ctrl.signal.aborted && c.definition)
          setConfig({ doc: readDocument(c.definition), revision: c.revision });
      })
      .catch((e) => {
        if (!ctrl.signal.aborted) setError(e.message);
      });
    return () => ctrl.abort();
  }, [flowPath, supplied]);
  const fields =
    config?.doc.nodes.find((n) => n.type === "start")?.outputs ?? [];
  async function submit() {
    if (!config || sending.current) return;
    const inputs: Record<string, unknown> = Object.create(null);
    for (const f of fields) {
      const raw = values[f.name] ?? (f.type === "boolean" ? "false" : "");
      try {
        inputs[f.name] = f.type === "string" ? raw : JSON.parse(raw);
      } catch {
        setError("请检查 " + f.name + " 的输入格式");
        return;
      }
    }
    sending.current = true;
    setBusy(true);
    setError("");
    try {
      const task = await api<{ id: string }>("POST", flowPath + "/tasks", {
        revision: config.revision,
        inputs,
      });
      if (mounted.current) submitted(task.id);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      sending.current = false;
      setBusy(false);
    }
  }
  return (
    <form
      className="task-form"
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      {!config && !error && <p role="status">正在读取输入字段…</p>}
      {fields.map((f) => (
        <label key={f.name}>
          <span>
            {f.name} <small>· {f.type}</small>
          </span>
          {f.type === "boolean" ? (
            <select
              disabled={busy}
              value={values[f.name] ?? "false"}
              onChange={(e) =>
                setValues({ ...values, [f.name]: e.target.value })
              }
            >
              <option>false</option>
              <option>true</option>
            </select>
          ) : (
            <textarea
              rows={4}
              disabled={busy}
              required={f.type !== "string"}
              placeholder={
                f.type === "string" ? "输入业务文本" : "输入 JSON 值"
              }
              value={values[f.name] ?? ""}
              onChange={(e) =>
                setValues({ ...values, [f.name]: e.target.value })
              }
            />
          )}
        </label>
      ))}
      {error && (
        <p className="task-error" role="alert">
          {error}
        </p>
      )}
      <div className="task-submit">
        <button className="task-primary" disabled={!config || busy}>
          <Play size={15} />
          {busy ? "正在提交…" : "开始运行"}
        </button>
      </div>
    </form>
  );
}

function TaskDetail({
  path,
  update,
}: {
  path: string;
  update?: (task: Task) => void;
}) {
  const { data: task, error } = useTaskFeed<Task>(path, refreshTask);
  const [cancelling, setCancelling] = useState(false);
  const [actionError, setActionError] = useState("");
  useEffect(() => {
    if (task) update?.(task);
  }, [task, update]);
  async function cancel() {
    setCancelling(true);
    try {
      await api("POST", path + "/cancel");
    } catch (e) {
      setActionError((e as Error).message);
      setCancelling(false);
    }
  }
  return (
    <>
      {error && (
        <p role="alert" className="task-error">
          {error}
        </p>
      )}
      {!task && !error && <p role="status">正在读取执行结果…</p>}
      {task && (
        <>
          <div className="task-meta">
            <Badge status={task.status} />
            <strong>任务 {task.id.slice(0, 8)}</strong>
            <small>
              {date.format(task.created_at)} · {elapsed(task)}
            </small>
          </div>
          {task.error && (
            <p role="alert" className="task-error">
              {task.error}
            </p>
          )}
          <details className="task-inputs">
            <summary>运行输入</summary>
            <Fields values={task.inputs} />
          </details>
          <TaskTopology task={task} />
          {task.status === "running" && (
            <div className="task-actions">
              <small>关闭弹窗后，任务会继续运行。</small>
              <button disabled={cancelling} onClick={cancel}>
                {cancelling ? "正在取消…" : "取消此任务"}
              </button>
            </div>
          )}
          {actionError && task.status === "running" && (
            <p className="task-error" role="alert">
              {actionError}
            </p>
          )}
        </>
      )}
    </>
  );
}

export function WorkflowTasks({
  flowID,
  name,
  entry,
  config,
  allowRun = true,
  onResults,
  close,
}: {
  flowID: string;
  name: string;
  entry: TaskEntry;
  config?: RunConfig;
  allowRun?: boolean;
  onResults?: (task: Task) => void;
  close: () => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const [screen, setScreen] = useState<Screen>(entry);
  const flowPath = base + "/" + encodeURIComponent(flowID);
  useEffect(() => {
    const dialog = ref.current!;
    dialog.showModal();
    return () => dialog.close();
  }, []);
  const title =
    screen === "new"
      ? "运行工作流"
      : screen === "list"
        ? "任务列表"
        : "执行结果";
  return (
    <dialog
      className={
        "wf-task-dialog" +
        (typeof screen === "object" ? " task-detail-dialog" : "")
      }
      ref={ref}
      aria-labelledby="workflow-task-title"
      onCancel={(e) => {
        e.preventDefault();
        close();
      }}
    >
      <div className="task-head">
        <div>
          {typeof screen === "string" && <small>{name}</small>}
          <h2 id="workflow-task-title">{title}</h2>
        </div>
        <button className="task-close" aria-label="关闭弹窗" onClick={close}>
          <X size={18} />
        </button>
      </div>
      <div className="task-body">
        {screen === "new" ? (
          <TaskForm
            flowPath={flowPath}
            supplied={config}
            submitted={(task) => setScreen({ task })}
          />
        ) : screen === "list" ? (
          <TaskList
            path={flowPath + "/tasks"}
            open={(task) => setScreen({ task })}
          />
        ) : (
          <TaskDetail
            key={screen.task}
            path={flowPath + "/tasks/" + encodeURIComponent(screen.task)}
            update={onResults}
          />
        )}
      </div>
      <div className="task-foot">
        {screen !== "list" && (
          <button onClick={() => setScreen("list")}>
            {screen === "new" ? <List size={15} /> : <ChevronLeft size={15} />}
            任务列表
          </button>
        )}
        {screen !== "new" && (
          <button
            disabled={!allowRun}
            title={allowRun ? "运行工作流" : "保存工作流后可运行"}
            onClick={() => setScreen("new")}
          >
            <Plus size={15} />
            新运行
          </button>
        )}
      </div>
    </dialog>
  );
}
