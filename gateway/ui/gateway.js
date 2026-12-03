const field = id => document.getElementById(id);
const pageURL = new URL(location.href);
const initialAgent = pageURL.searchParams.get("agent");
let agents, hooks, revision, hookRevision, editingHook;
if (initialAgent) document.body.dataset.login += "&agent=" + encodeURIComponent(initialAgent);

async function loadGateway() {
  const data = await request("GET");
  agents = data.agents;
  hooks = data.config.webhook_services || {};
  revision = data.config.revision;
  const entries = Object.entries(agents).sort(([,a],[,b]) => a.name.localeCompare(b.name));
  for (const [id, agent] of entries) {
    const label = agent.name + " · " + id;
    field("deliveryTarget").add(new Option(label, id));
    field("hookAgent").add(new Option(label, id));
    addRoute(id, agent);
  }
  if (initialAgent && Object.hasOwn(agents, initialAgent)) {
    field("deliveryTarget").value = initialAgent;
  } else if (initialAgent) {
    field("loadError").textContent = "原地址中的 Agent 已删除，当前展示随机投递地址。";
  }
  field("deliveryTarget").disabled = false;
  field("newHook").disabled = entries.length === 0;
  field("routeTable").hidden = entries.length === 0;
  field("routeEmpty").hidden = entries.length > 0;
  for (const button of document.querySelectorAll("[data-copy]")) button.disabled = false;
  showAddresses();
  renderHooks();
}

function showAddresses() {
  const id = field("deliveryTarget").value;
  field("httpAddress").value = ingressURL(id, false);
  field("wsAddress").value = ingressURL(id, true);
  const running = Object.values(agents).filter(agent => agent.running);
  const httpCount = running.filter(agent => agent.ingress.webhook).length;
  const streamCount = running.filter(agent => agent.ingress.websocket).length;
  field("routingHint").textContent = id
    ? "地址已指定目标 Agent。已开启的协议可在 Agent 停止期间继续接收并排队。"
    : `可随机投递的运行中 Agent：Webhook ${httpCount} 个，WebSocket ${streamCount} 个。`;
  field("copyResult").textContent = "";
}
field("deliveryTarget").onchange = () => {
  const id = field("deliveryTarget").value;
  if (id) pageURL.searchParams.set("agent", id);
  else pageURL.searchParams.delete("agent");
  history.replaceState(null, "", pageURL);
  document.body.dataset.login = "login.html?next=gateway" + (id ? "&agent=" + encodeURIComponent(id) : "");
  showAddresses();
};
for (const button of document.querySelectorAll("[data-copy]")) {
  button.onclick = async () => {
    if (await copyAddress(field(button.dataset.copy).value)) field("copyResult").textContent = "地址已复制";
  };
}

function addRoute(id, agent) {
  const row = field("routeRow").content.firstElementChild.cloneNode(true);
  const webhook = row.querySelector('[data-protocol="webhook"]');
  const websocket = row.querySelector('[data-protocol="websocket"]');
  const save = row.querySelector("button");
  row.querySelector("strong").textContent = agent.name;
  row.querySelector("small").textContent = (agent.running ? "运行中" : "已停止") + " · " + id;
  for (const input of [webhook, websocket]) {
    input.checked = agent.ingress[input.dataset.protocol];
    input.setAttribute("aria-label", agent.name + " " + input.dataset.protocol);
  }
  save.setAttribute("aria-label", "保存 " + agent.name + " 的接收协议");
  const checkChanges = () => {
    save.disabled = agent.ingress.webhook === webhook.checked && agent.ingress.websocket === websocket.checked;
  };
  row.onchange = checkChanges;
  save.onclick = async () => {
    const ingress = {webhook: webhook.checked, websocket: websocket.checked};
    save.disabled = webhook.disabled = websocket.disabled = true;
    try {
      const reply = await request("POST", {action:"set_ingress", agent_id:id, revision, ingress});
      revision = reply.revision;
      agent.ingress = ingress;
      showAddresses();
      field("routeResult").textContent = "已保存 " + agent.name + " 的接收协议";
    } catch (error) {
      field("routeResult").textContent = error.message;
    } finally {
      webhook.disabled = websocket.disabled = false;
      checkChanges();
    }
  };
  field("routes").append(row);
}

function openHook(agentID = "", name = "", hook = {}) {
  hookRevision = revision;
  editingHook = name;
  const target = field("hookAgent");
  target.value = agentID || field("deliveryTarget").value || target.options[0].value;
  target.disabled = Boolean(name);
  field("hookTitle").textContent = name ? "编辑 " + name : "新增服务";
  field("hookName").value = name;
  field("hookName").readOnly = Boolean(name);
  field("hookPrompt").value = hook.prompt || "";
  field("allowPrompt").checked = Boolean(hook.allow_prompt);
  field("hookToken").type = "password";
  field("hookToken").value = "";
  field("hookToken").required = !name;
  field("hookToken").placeholder = name ? "留空沿用当前令牌" : "输入至少 32 字节或生成令牌";
  field("hookResult").textContent = "";
  field("hookDialog").showModal();
  field(name ? "hookPrompt" : "hookName").focus();
}

function addHookAddress(item, label, path) {
  const line = document.createElement("div");
  const text = document.createElement("code");
  const button = document.createElement("button");
  const address = new URL(path, location.origin).href;
  line.className = "endpoint-row";
  text.className = "hook-url";
  text.textContent = address;
  button.textContent = "复制" + label + "地址";
  button.onclick = async () => {
    if (await copyAddress(address)) field("hookNotice").textContent = label + "地址已复制";
  };
  line.append(text, button);
  item.append(line);
}

function renderHooks(focusAgent, focusName) {
  const list = field("hookList");
  list.replaceChildren();
  for (const [id, agent] of Object.entries(agents).sort(([,a],[,b]) => a.name.localeCompare(b.name))) {
    for (const [name, hook] of Object.entries(hooks[id] || {}).sort(([a],[b]) => a.localeCompare(b))) {
      const item = document.createElement("li");
      const title = document.createElement("strong");
      const owner = document.createElement("small");
      title.textContent = name;
      owner.textContent = "绑定 Agent · " + agent.name + " · " + id;
      item.append(title, owner);
      const target = encodeURIComponent(id), service = encodeURIComponent(name);
      addHookAddress(item, "异步投递", "/v1/gateway/services/" + target + "/" + service);
      addHookAddress(item, "同步回复", "/v1/agents/" + target + "/webhook/" + service);
      const actions = document.createElement("div");
      const edit = document.createElement("button"), remove = document.createElement("button");
      actions.className = "actions";
      edit.textContent = "编辑";
      edit.onclick = () => openHook(id, name, hook);
      remove.textContent = "删除";
      remove.className = "danger";
      remove.onclick = async () => {
        if (!confirm("删除 " + agent.name + " 的 Webhook 服务「" + name + "」？")) return;
        remove.disabled = true;
        try {
          const result = await request("POST", {action:"delete_hook", revision, agent_id:id, service:name});
          revision = result.revision;
          delete hooks[id][name];
          renderHooks();
          field("hookNotice").textContent = "已删除 " + name;
        } catch (error) {
          field("hookNotice").textContent = error.message;
          remove.disabled = false;
        }
      };
      actions.append(edit, remove);
      item.append(actions);
      list.append(item);
      if (focusAgent === id && focusName === name) { item.tabIndex = -1; item.focus(); }
    }
  }
  if (!list.children.length) list.textContent = "尚未添加服务";
}

field("newHook").onclick = () => openHook();
field("cancelHook").onclick = () => field("hookDialog").close();
field("hookDialog").addEventListener("close", () => {
  field("hookToken").value = "";
  field("hookToken").type = "password";
});
field("hookDialog").addEventListener("cancel", event => {
  if (field("hookFields").disabled) event.preventDefault();
});
field("generateToken").onclick = async () => {
  const bytes = crypto.getRandomValues(new Uint8Array(32));
  const token = field("hookToken");
  token.value = Array.from(bytes, b => b.toString(16).padStart(2,"0")).join("");
  try {
    await navigator.clipboard.writeText(token.value);
    field("hookResult").textContent = "令牌已复制，请保存到调用方。";
  } catch {
    token.type = "text";
    token.select();
    field("hookResult").textContent = "请复制所选令牌后保存。";
  }
};
field("hookForm").onsubmit = async event => {
  event.preventDefault();
  if (field("hookFields").disabled) return;
  const id = field("hookAgent").value, name = field("hookName").value;
  const hook = {prompt:field("hookPrompt").value.trim(), allow_prompt:field("allowPrompt").checked};
  field("hookFields").disabled = true;
  try {
    const result = await request("POST", {action:editingHook ? "update_hook" : "create_hook",
      revision:hookRevision, agent_id:id, service:name, hook:{...hook, token:field("hookToken").value}});
    revision = result.revision;
    hooks[id] = {...hooks[id], [name]:hook};
    field("hookDialog").close();
    renderHooks(id, name);
    field("hookNotice").textContent = "已保存 " + name;
  } catch (error) {
    field("hookResult").textContent = error.message;
  } finally {
    field("hookFields").disabled = false;
  }
};

loadGateway().catch(error => field("loadError").textContent = error.message);
window.addEventListener("pageshow", event => { if (event.persisted) location.reload(); });
