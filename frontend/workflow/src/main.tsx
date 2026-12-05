import { createRoot } from "react-dom/client";
import { WorkflowList } from "./WorkflowList";
import { api, base } from "./api";
import { Editor } from "./Editor";
import type { Catalog } from "./dsl";
import "@xyflow/react/dist/style.css";
import "./editor.css";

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
