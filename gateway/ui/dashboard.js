const $ = id => document.getElementById(id);
const titles = {overview:"Agent 管理", models:"模型管理", skills:"技能", services:"服务配置", storage:"存储配置"};
const ruleNames = ["request_rate","error_ratio","p95_latency_seconds"];
let data, editingRevision;
function notice(message) { $("notice").textContent = message; }
function render() {
  const cfg=data.config;
  renderAgents();
  for (const [id,key] of [["queued","queued"],["processing","running"],["failed","failed"]]) $(id).textContent=data.counts[key] || 0;
  $("active").textContent=data.active_backend;
  $("pending").textContent=cfg.backend;
  $("backend").replaceChildren(...data.backends.map(name=>new Option(name,name)));
  $("backend").value=cfg.backend;
  $("catalog").replaceChildren();
  for (const [name,skill] of Object.entries(cfg.services).sort(([a],[b])=>a.localeCompare(b))) {
    const li=document.createElement("li"), label=document.createElement("div"), owner=document.createElement("small"), edit=document.createElement("button");
    label.textContent=name; owner.textContent=skill.owner; label.append(owner);
    edit.textContent="编辑"; edit.onclick=()=>editor(name,skill); li.append(label,edit); $("catalog").append(li);
  }
  $("add").disabled=$("refresh").disabled=false;
  $("saveStorage").disabled=true;
  $("createSkill").disabled=$("importSkill").disabled=false;
  renderSkills();
  renderModels();
}
async function refresh() { data=await request("GET"); render(); }
async function change(action,fields={},revision=data.config.revision) {
  await request("POST",{revision,action,...fields});
  await refresh();
  notice("已保存 · 配置版本 "+data.config.revision);
}
function handle(fn) {
  return async event=>{
    event.preventDefault();
    try {await fn(event);} catch(error){notice(error.message);}
  };
}
function editor(name="",skill={owner:"",runbook:"",checks:[]}) {
  editingRevision=data.config.revision;
  $("editor").hidden=false; $("editTitle").textContent=name?"编辑服务":"新增服务";
  $("name").value=name; $("name").readOnly=!!name; $("delete").hidden=!name;
  $("owner").value=skill.owner; $("runbook").value=skill.runbook; $("checks").value=skill.checks.join("\n");
  for(const key of ruleNames) $(key).value=skill.prometheus_rules?.[key] || "";
  $("editor").scrollIntoView({block:"nearest"});
}
for(const key of ruleNames) {
  const label=document.createElement("label"), input=document.createElement("input");
  label.textContent=key; input.id=key; label.append(input); $("rules").append(label);
}
function showDashboardTab() {
  const fragment = location.hash.slice("#tab-".length);
  const tab = location.hash.startsWith("#tab-") && Object.hasOwn(titles, fragment) ? fragment : "overview";
  for (const link of document.querySelectorAll("nav [data-tab]")) {
    const active = link.dataset.tab === tab;
    $(link.dataset.tab).hidden = !active;
    if (active) link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
  }
  $("heading").textContent = titles[tab];
}
window.addEventListener("hashchange", showDashboardTab);
showDashboardTab();
$("logout").onclick=handle(async()=>{
  const response=await fetch("/v1/dashboard/logout",{method:"POST",redirect:"error"});
  if (!response.ok) throw new Error("退出失败，请重试");
  location.replace("login.html");
});
$("refresh").onclick=handle(async()=>{await refresh();notice("状态已刷新");});
let editingAgent, agentRevision;
function openAgentEditor(id, agent={}) {
  editingAgent=id; agentRevision=data.config.revision;
  $("agentEditorTitle").textContent=id?"编辑 Agent":"新增 Agent";
  $("agentName").value=agent.name || "";
  $("agentDescription").value=agent.description || "";
  $("agentEditor").hidden=false;
  $("agentName").focus();
}
$("newAgent").onclick=()=>openAgentEditor("");
$("cancelAgent").onclick=()=>$("agentEditor").hidden=true;
$("agentEditor").onsubmit=handle(async()=>{
  await change(editingAgent?"edit_agent":"create_agent",{agent_id:editingAgent,name:$("agentName").value,description:$("agentDescription").value},agentRevision);
  $("agentEditor").hidden=true;
});
function renderAgents() {
  const entries=Object.entries(data.agents).sort(([,a],[,b])=>a.name.localeCompare(b.name));
  const list=$("agents");
  list.replaceChildren();
  for(const [id,agent] of entries) {
    const row=$("agentRow").content.firstElementChild.cloneNode(true);
    const menu = row.querySelector(".agent-menu");
    const trigger = menu.querySelector("summary");
    trigger.setAttribute("aria-label",agent.name+" 的操作");
    row.querySelector(".mark").textContent=Array.from(agent.name)[0];
    row.querySelector(".agent-name").textContent=agent.name;
    row.querySelector("small").textContent=agent.running?"运行中":"已停止";
    row.querySelector(".agent-summary").textContent=(agent.model || "尚未配置模型")+" · "+data.workers+" 个工作线程 · "+(agent.selected_skills ?? data.skill_index).length+" 项技能";
    row.querySelector(".agent-description").textContent=agent.description;
    for(const link of row.querySelectorAll("[data-page]")) link.href=link.dataset.page+".html?agent="+encodeURIComponent(id);
    for(const button of row.querySelectorAll("[data-action]")) {
      const action=button.dataset.action;
      button.disabled=(action==="start" && (agent.running || !agent.model)) || (["stop","restart"].includes(action) && !agent.running);
      button.onclick=handle(async()=>{
        menu.open=false;
        trigger.focus();
        if(action.startsWith("copy_")){
          const stream=action==="copy_stream";
          const copied=await copyAddress(ingressURL(id,stream));
          notice((copied?"已复制 ":"手动复制 · ")+agent.name+" · "+(stream?"WebSocket":"Webhook")+(agent.ingress[stream?"websocket":"webhook"]?" 地址":" 地址（当前已关闭）"));
          return;
        }
        if(action==="edit"){openAgentEditor(id,agent);return;}
        if(action!=="start" && !confirm("确认"+button.textContent+"「"+agent.name+"」？"+(action==="delete_agent"?"删除后无法恢复该 Agent 配置。":""))) return;
        await change(action,{agent_id:id});
      });
    }
    list.append(row);
  }
  $("noAgents").hidden=!!entries.length;
  $("newAgent").disabled=false;
  const target=$("modelAgent"), previous=target.value;
  target.replaceChildren(...entries.map(([id,a])=>new Option(a.name,id)));
  if(data.agents[previous]) target.value=previous;
  else if(data.agents[data.config.primary_agent_id || "sre"]) target.value=data.config.primary_agent_id || "sre";
}
document.addEventListener("click",event=>{
  const open=$("agents").querySelector("details[open]");
  if(open && !open.contains(event.target)) open.open=false;
});
document.addEventListener("keydown",event=>{
  const open=$("agents").querySelector("details[open]");
  if(event.key==="Escape" && open) {
    open.open=false;
    open.querySelector("summary").focus();
  }
});
$("modelAgent").onchange=renderModels;
$("add").onclick=()=>editor();
$("cancel").onclick=()=>$("editor").hidden=true;
$("editor").onsubmit=handle(async()=>{
  const name=$("name").value.trim();
  if(!$("name").readOnly && Object.hasOwn(data.config.services,name)) throw new Error("服务名已存在，请编辑已有技能。");
  const skill={owner:$("owner").value.trim(),runbook:$("runbook").value.trim(),checks:$("checks").value.split("\n").map(s=>s.trim()).filter(Boolean),
    prometheus_rules:Object.fromEntries(ruleNames.filter(k=>$(k).value.trim()).map(k=>[k,$(k).value.trim()]))};
  await change("save_skill",{service:name,skill},editingRevision); $("editor").hidden=true;
});
$("delete").onclick=handle(async()=>{
  if(confirm("确认移除 "+$("name").value+" 的服务配置？")) {
    await change("delete_skill",{service:$("name").value},editingRevision); $("editor").hidden=true;
  }
});
$("backend").onchange=()=>$("saveStorage").disabled=$("backend").value===data.config.backend;
$("storageForm").onsubmit=handle(async()=>{await change("storage",{backend:$("backend").value});});

let documentName = "", documentRevision;
const starter = `---
name:
description:
---

`;
function editDocument(source,name="") {
  documentName=name;
  documentRevision=data.config.revision;
  $("documentForm").hidden=false;
  $("documentTitle").textContent=name?"编辑 "+name:"添加技能";
  $("removeDocument").hidden=!name;
  $("skillSource").value=source;
  $("skillSource").focus();
}
function renderSkills(){
  if(!data)return;
  const search=$("skillSearch").value.trim().toLowerCase();
  for(const [id,entries] of [["installed",data.skill_index],["library",data.library]]){
    const list=$(id); list.replaceChildren();
    for(const entry of entries.filter(x=>(x.name+" "+x.description).toLowerCase().includes(search))){
      const card=document.createElement("li"), name=document.createElement("h3"), desc=document.createElement("p"), action=document.createElement("button");
      name.textContent=entry.name; desc.textContent=entry.description;
      const installed=Object.hasOwn(data.config.documents || {},entry.name);
      action.textContent=installed?"查看 / 编辑":"安装";
      action.onclick=handle(async()=>{
        if(installed){editDocument(data.config.documents[entry.name],entry.name);return;}
        await change("install_document",{document:data.library_documents[entry.name]});
      });
      card.append(name,desc,action);list.append(card);
    }
    if(!list.children.length)list.textContent=search?"没有匹配的技能":"尚未安装技能，可创建、导入或从技能库安装。";
  }
}
$("skillSearch").oninput=renderSkills;
$("createSkill").onclick=()=>editDocument(starter);
$("importSkill").onclick=()=>$("skillFile").click();
$("skillFile").onchange=handle(async()=>{
  const file=$("skillFile").files[0]; $("skillFile").value="";
  if(!file)return;
  if(file.size>16384)throw new Error("SKILL.md 最大 16 KiB");
  editDocument(await file.text());
});
$("closeDocument").onclick=()=>$("documentForm").hidden=true;
$("documentForm").onsubmit=handle(async()=>{
  await change(documentName?"update_document":"install_document",{name:documentName,document:$("skillSource").value},documentRevision);
  $("documentForm").hidden=true;
});
$("removeDocument").onclick=handle(async()=>{
  if(!confirm("卸载 "+documentName+"？"))return;
  await change("remove_document",{name:documentName},documentRevision);$("documentForm").hidden=true;
});
$("exportDocument").onclick=()=>{
  const url=URL.createObjectURL(new Blob([$("skillSource").value],{type:"text/markdown;charset=utf-8"}));
  const link=document.createElement("a");link.href=url;link.download="SKILL.md";link.click();
  setTimeout(()=>URL.revokeObjectURL(url),1000);
};

let editingModel = "", modelRevision;
function renderModels() {
  const entries = Object.entries(data.config.models || {}).sort(([,a],[,b]) => a.name.localeCompare(b.name));
  if (data.environment_model) entries.unshift(["env",{name:data.environment_model}]);
  const agentID = $("modelAgent").value;
  const target = data.agents[agentID];
  const active = target?.model ? target.active_model || "env" : "";
  const list = $("modelList");
  list.replaceChildren();
  for (const [id, profile] of entries) {
    const card = $("modelCard").content.firstElementChild.cloneNode(true);
    const provider = Array.from($("modelProvider").options).find(o => o.value === profile.provider)?.textContent || profile.provider || "环境配置";
    card.querySelector("h3").textContent = profile.name;
    card.querySelector(".model-icon").textContent = provider.slice(0,1);
    card.querySelector(".model-provider").textContent = provider;
    card.querySelector(".model-endpoint").textContent = profile.base_url || (id === "env" ? "从环境变量加载" : "厂商默认地址");
    const pending = id === active && target?.model_changes_pending;
    if (pending) card.querySelector(".model-active").textContent = "待启用 · 当前使用 " + target.model;
    card.classList.toggle("is-active", id === active);
    card.querySelector(".model-active").hidden = id !== active;
    for (const button of card.querySelectorAll("button")) {
      const action = button.dataset.modelAction;
      button.hidden = (action === "edit" && id === "env") || (action === "activate" && (!target || (id === active && !pending)));
      button.onclick = () => {
        if (action === "edit") { openModel(id); return; }
        const payload = {action,revision:data.config.revision};
        if(action==="activate") payload.agent_id=agentID;
        if (id !== "env") payload.id = id;
        runModelAction(payload, profile.name, card.querySelector(".model-feedback"));
      };
    }
    list.append(card);
  }
  $("modelEmpty").hidden = entries.some(([id]) => id !== "env");
  $("addModel").disabled = false;
}
function feedback(target,state,message) {
  target.dataset.state = state;
  target.textContent = message;
}
function modelFeedback(state,message) { feedback($("modelResult"),state,message); }
function openModel(id) {
  editingModel = id;
  modelRevision = data.config.revision;
  const profile = data.config.models?.[id];
  $("modelForm").hidden = false;
  $("modelFormTitle").textContent = profile ? "编辑模型" : "添加模型";
  modelFeedback("", "");
  $("modelProvider").value = profile?.provider || "openai";
  $("modelName").value = profile?.name || "";
  $("modelURL").value = profile?.base_url || "";
  $("modelKey").value = "";
  $("modelKey").placeholder = profile ? "留空沿用已保存的密钥" : "输入 API Key";
  updateModelConstraints();
  $("modelName").focus();
}
function updateModelConstraints() {
  const profile = data.config.models?.[editingModel];
  $("modelName").required = true;
  $("modelURL").required = $("modelProvider").value === "openai-compatible";
  $("modelKey").required = !profile || profile.provider !== $("modelProvider").value || (profile.base_url || "") !== $("modelURL").value.trim();
}
$("modelForm").addEventListener("input", () => modelFeedback("", ""));
$("modelForm").addEventListener("invalid", event => {
  const label = event.target.labels?.[0]?.firstChild?.textContent || "模型配置";
  modelFeedback("error", label + "：" + event.target.validationMessage);
}, true);
$("addModel").onclick = () => openModel("");
function closeModel() {
  $("modelKey").value = "";
  $("modelForm").hidden = true;
}
$("cancelModel").onclick = closeModel;
$("modelProvider").onchange = $("modelURL").oninput = updateModelConstraints;
$("modelForm").onsubmit = handle(async event => {
  const profile = {provider:$("modelProvider").value, name:$("modelName").value.trim(),
    base_url:$("modelURL").value.trim(), api_key:$("modelKey").value};
  const payload = {action:event.submitter?.value || "test", revision:modelRevision, profile};
  if (editingModel) payload.id = editingModel;
  await runModelAction(payload,profile.name,$("modelResult"));
});
async function runModelAction(payload,name,target) {
  const controls = [...$("modelList").querySelectorAll("button"), $("modelAgent"), $("addModel"), $("modelFields"), $("refresh")];
  controls.forEach(el => el.disabled = true);
  feedback(target,"pending",payload.action === "save" ? "正在保存模型配置…" : "正在测试 " + name + " 的连接…");
  try {
    await request("POST",payload,"/v1/dashboard/model");
    if (payload.action === "test") {
      feedback(target,"success","连接成功：" + name + " 已回复测试请求。");
      return;
    }
    closeModel();
    await refresh();
    notice(payload.action === "save" ? "已保存 " + name : "已切换到 " + name);
  } catch (error) {
    feedback(target,"error",(payload.action === "test" ? "连接测试失败：" : payload.action === "save" ? "模型保存失败：" : "模型切换失败：") + error.message);
  } finally {
    controls.forEach(el => el.disabled = false);
  }
}

refresh().catch(error=>notice(error.message));
window.addEventListener("pageshow",event=>{if(event.persisted) location.reload();});
