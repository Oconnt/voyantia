const el = id => document.getElementById(id);
let cursor = "";
let service = "";

async function api(path, method = "GET") {
  const response = await fetch(path, {
    method, credentials: "same-origin",
    cache: "no-store",
    redirect: "error"
  });
  if (response.status === 401) {
    const id = new URLSearchParams(location.search).get("id") || "";
    location.replace("login.html?next=incidents" + (/^[a-f0-9]{64}$/.test(id) ? "&id=" + id : ""));
    throw new Error("请重新登录");
  }
  if (!response.ok) throw new Error("查询失败，HTTP " + response.status);
  return response.json();
}

async function list() {
  el("query").querySelector("button").disabled = el("more").disabled = true;
  try {
    const params = new URLSearchParams({service, cursor});
    const page = await api("/v1/dashboard/incidents?" + params);
    for (const incident of page.incidents || []) {
      const li = document.createElement("li");
      const button = document.createElement("button");
      button.textContent = [incident.service || incident.source, incident.name || incident.event_id, incident.state].join(" · ");
      button.onclick = () => detail(incident.id).catch(showError);
      li.append(button);
      el("items").append(li);
    }
    cursor = page.next_cursor;
    el("more").hidden = !cursor;
    el("status").textContent = "已加载 " + el("items").children.length + " 条记录";
  } finally {
    el("query").querySelector("button").disabled = el("more").disabled = false;
  }
}
function showError(error) { el("status").textContent = error.message; }
el("query").onsubmit = event => {
  event.preventDefault();
  cursor = "";
  service = el("service").value.trim();
  el("items").replaceChildren();
  el("detail").textContent = "";
  selected = "";
  el("workflow").hidden = el("raw").hidden = el("title").hidden = el("more").hidden = true;
  list().catch(showError);
};
el("more").onclick = () => list().catch(showError);

window.addEventListener("pageshow", event => {
  if (event.persisted) location.reload();
});
list().catch(showError);

const phases = {queued:"等待调度",provisioning:"准备工作区",recovering_runtime:"重建执行实例",diagnosing:"采集证据",planning:"制定计划",waiting_approval:"等待审批",executing:"执行处置",verifying:"效果复检",reporting:"生成报告",closed:"已结案"};
const sandboxes = {pending:"待创建",starting:"启动中",running:"运行中",suspending:"正在挂起",suspended:"已挂起",resuming:"恢复中",lost:"实例丢失",terminating:"回收中",awaiting_archive:"保留卷等待归档",retained:"保留工作区",terminated:"已回收"};
const deliveryStates = {pending:"待投递",sending:"投递中",delivered:"已交付",needs_operator:"需要人工处理"};
let selected = "";
let detailRequest = 0;
async function detail(id) {
  selected = id;
  const request = ++detailRequest;
  const path = "/v1/dashboard/incidents/" + encodeURIComponent(id);
  const record = await api(path);
  if (request !== detailRequest || selected !== id) return;
  el("title").hidden = el("raw").hidden = false;
  el("detail").textContent = JSON.stringify(record, null, 2);
  const flow = record.workflow;
  el("raw").open = !flow;
  el("workflow").hidden = !flow;
  if (!flow) return;
  el("cancelTask").hidden = Boolean(flow.action) || ["closed","reporting"].includes(flow.phase);
  el("cancelTask").onclick = async () => {
    if (!window.confirm("取消此任务并撤销尚未执行的处置计划？")) return;
    try { await api(path + "/cancel", "POST"); if (selected === id) await detail(id); }
    catch (err) { showError(err); }
  };
  const backend = {local:"本机", docker:"Docker", k8s:"Kubernetes"}[flow.backend];
  el("outcome").textContent = [record.report?.outcome || phases[flow.phase] || flow.phase, backend].filter(Boolean).join(" · ");
  el("summary").textContent = record.report?.summary || record.message || record.name;
  el("timeline").replaceChildren();
  for (const step of flow.timeline || []) {
    const li = document.createElement("li");
    li.textContent = [new Date(step.at).toLocaleString(), phases[step.phase], sandboxes[step.sandbox], "第 " + step.generation + " 代",step.action].filter(Boolean).join(" · ");
    el("timeline").append(li);
  }
  el("deliveries").replaceChildren();
  if (!flow.deliveries?.length) el("deliveries").textContent = "暂无投递记录";
  for (const delivery of flow.deliveries || []) {
    const li = document.createElement("li");
    li.textContent = [delivery.channel, deliveryStates[delivery.state], delivery.state === "delivered" ? delivery.receipt : ""].filter(Boolean).join(" · ");
    if (delivery.state === "needs_operator") {
      const retry = document.createElement("button");
      retry.textContent = "重新核对并投递";
      retry.onclick = async () => {
        retry.disabled = true;
        try {
          await api(path + "/deliveries/" + encodeURIComponent(delivery.channel) + "/retry", "POST");
          if (selected === id) await detail(id);
        } catch (err) { showError(err); retry.disabled = false; }
      };
      li.append(" ",retry);
    }
    el("deliveries").append(li);
  }
}
el("refresh").onclick = () => detail(selected).catch(showError);
const linkedIncident = new URLSearchParams(location.search).get("id");
if (linkedIncident && /^[a-f0-9]{64}$/.test(linkedIncident)) detail(linkedIncident).catch(showError);
