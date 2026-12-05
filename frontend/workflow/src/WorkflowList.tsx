import { useEffect, useRef, useState } from "react";
import { List, Play, Plus, Search, X } from "lucide-react";
import { api, base } from "./api";
import type { Catalog } from "./dsl";
import { WorkflowPreview } from "./WorkflowPreview";
import { WorkflowTasks, type TaskEntry } from "./WorkflowTasks";

import "./workflow-list.css";

export function WorkflowList({ catalog }: { catalog: Catalog }) {
  const [data, setData] = useState(catalog);
  const [search, setSearch] = useState("");
  const [terms, setTerms] = useState<string[]>([]);
  const [tasks, setTasks] = useState<{ id: string; name: string; entry: TaskEntry } | null>(null);
  const openedTask = useRef(false);

  // Recheck on return from a task dialog or another tab, and while the list is visible.
  useEffect(() => {
    if (tasks) {
      openedTask.current = true;
      return;
    }
    const ctrl = new AbortController();
    let pending = false;
    async function refresh() {
      if (pending || document.hidden) return;
      pending = true;
      try {
        const next = await api<Catalog>("GET", base, undefined, ctrl.signal);
        if (!ctrl.signal.aborted) setData((previous) => {
          if (previous.revision !== next.revision) return next;
          const items = previous.items || [];
          const status = new Map(next.items?.map((w) => [w.id, w.running]));
          if (!items.some((w) => status.get(w.id) !== w.running)) return previous;
          return { ...previous, items: items.map((w) => ({ ...w, running: status.get(w.id) ?? w.running })) };
        });
      } catch {
        // Keep the last successful snapshot through a temporary connection loss.
      } finally { pending = false; }
    }
    if (openedTask.current) {
      openedTask.current = false;
      void refresh();
    }
    const timer = window.setInterval(refresh, 15000);
    document.addEventListener("visibilitychange", refresh);
    return () => {
      ctrl.abort();
      clearInterval(timer);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, [tasks]);

  const filters = [...terms, search.trim()].filter(Boolean).map((s) => s.toLowerCase());
  const rows = (data.items || []).filter((w) => {
    const text = (w.name + " " + w.description).toLowerCase();
    return filters.every((f) => text.includes(f));
  });
  function addTerm() {
    const term = search.trim();
    if (!term) return;
    if (!terms.some((t) => t.toLowerCase() === term.toLowerCase())) setTerms([...terms, term]);
    setSearch("");
  }
  return (
    <main className="flows">
      <header className="flow-heading">
        <div><small>Voyantia / 管理控制台</small><h1>工作流管理</h1></div>
        <a className="config-link primary create-flow" href="workflows.html?new=1"><Plus size={18}/>新建工作流</a>
      </header>
      <div className="flow-toolbar">
        <h2 id="workflow-list-title">工作流列表</h2>
        <div className="flow-search" role="search">
          <Search size={17} aria-hidden="true"/>
          {terms.map((t) => <button key={t} className="search-term" aria-label={"移除筛选词 " + t} onClick={() => setTerms(terms.filter((v) => v !== t))}>{t}<X size={12}/></button>)}
          <input type="search" aria-label="搜索工作流" title="搜索名称或说明，回车保留筛选词"
            placeholder={terms.length ? "继续筛选" : "搜索业务或工作流"} value={search}
            onChange={(e) => setSearch(e.target.value)} onKeyDown={(e) => {
              if (e.key === "Enter" && !e.nativeEvent.isComposing && e.nativeEvent.keyCode !== 229) addTerm();
            }}/>
        </div>
      </div>
      <ul className="flow-list" aria-labelledby="workflow-list-title">
        {rows.map((f) => (
          <li key={f.id} className={"flow-card" + (f.running ? " is-running" : "")}>
            <div className="flow-card-head">
              <h3><a className="flow-link" href={"workflows.html?id=" + encodeURIComponent(f.id)}>{f.name}</a></h3>
              <span className="flow-state">{f.running ? "运行中" : "空闲"}</span>
            </div>
            {f.description && <p className="flow-desc">{f.description}</p>}
            <small className="flow-count">{f.nodes} 个节点 · {f.edges} 条连接</small>
            <div className="flow-actions">
              <button className="primary" onClick={() => setTasks({ id: f.id, name: f.name, entry: "new" })}><Play size={15} fill="currentColor"/>运行</button>
              <button onClick={() => setTasks({ id: f.id, name: f.name, entry: "list" })}><List size={16}/>任务列表</button>
            </div>
            {f.preview && <WorkflowPreview graph={f.preview}/>}
          </li>
        ))}
      </ul>
      {!rows.length && <p className="empty">{filters.length ? "没有匹配的工作流。" : "还没有工作流。点击「新建工作流」开始编排。"}</p>}
      {tasks && <WorkflowTasks flowID={tasks.id} name={tasks.name} entry={tasks.entry} close={() => setTasks(null)}/>}
    </main>
  );
}
