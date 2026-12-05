import { createRoot } from "react-dom/client";
import { useState } from "react";
import { List, Play } from "lucide-react";
import { WorkflowTasks, type TaskEntry } from "./WorkflowTasks";
import { api, base } from "./api";
import { Editor } from "./Editor";
import type { Catalog } from "./dsl";
import "@xyflow/react/dist/style.css";
import "./editor.css";

function WorkflowList({ catalog }: { catalog: Catalog }) {
  const [search, set] = useState("");
  const [tasks, setTasks] = useState<{
    id: string;
    name: string;
    entry: TaskEntry;
  } | null>(null);
  const rows = (catalog.items || []).filter((w) =>
    (w.name + " " + w.description)
      .toLowerCase()
      .includes(search.trim().toLowerCase()),
  );
  return (
    <main className="flows">
      <header>
        <div>
          <small>Voyantia / 管理控制台</small>
          <h1>工作流管理</h1>
        </div>
        <div className="row">
          <a className="config-link primary" href="workflows.html?new=1">
            ＋ 新建工作流
          </a>
        </div>
      </header>
      <div className="row">
        <h2>工作流列表</h2>
        <input
          type="search"
          aria-label="搜索工作流"
          placeholder="搜索业务或工作流"
          value={search}
          onChange={(e) => set(e.target.value)}
        />
      </div>
      <ul>
        {rows.map((f) => (
          <li key={f.id} className="flow-card">
            <a
              className="flow-link"
              href={"workflows.html?id=" + encodeURIComponent(f.id)}
            >
              <span>
                <strong>{f.name}</strong>
                <small>{f.description}</small>
              </span>
              <small>
                {f.nodes} 个节点 · {f.edges} 条连接
              </small>
            </a>
            <div className="flow-actions">
              <button
                onClick={() =>
                  setTasks({ id: f.id, name: f.name, entry: "new" })
                }
              >
                <Play size={15} />
                运行
              </button>
              <button
                onClick={() =>
                  setTasks({ id: f.id, name: f.name, entry: "list" })
                }
              >
                <List size={15} />
                任务列表
              </button>
            </div>
          </li>
        ))}
      </ul>
      {!rows.length && (
        <p className="empty">
          {search
            ? "没有匹配的工作流。"
            : "还没有工作流。点击「新建工作流」开始编排。"}
        </p>
      )}
      {tasks && (
        <WorkflowTasks
          flowID={tasks.id}
          name={tasks.name}
          entry={tasks.entry}
          close={() => setTasks(null)}
        />
      )}
    </main>
  );
}
const query = new URLSearchParams(location.search),
  id = query.get("id"),
  editor = !!id || query.get("new") === "1";
document.body.classList.toggle("is-editor", editor);
const root = createRoot(document.getElementById("workflow-root")!);
root.render(
  <p className="wf-loading" role="status">
    正在加载工作流…
  </p>,
);
api<Catalog>("GET", id ? base + "/" + encodeURIComponent(id) : base)
  .then((catalog) => {
    root.render(
      editor ? (
        <Editor catalog={catalog} initialID={id} />
      ) : (
        <WorkflowList catalog={catalog} />
      ),
    );
  })
  .catch((e) =>
    root.render(
      <p className="wf-loading" role="alert">
        {e.message} <a href="workflows.html">返回工作流列表</a>
      </p>,
    ),
  );
