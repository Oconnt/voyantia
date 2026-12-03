const form = document.getElementById("configForm");
const model = document.getElementById("model");
const apply = document.getElementById("apply");
const result = document.getElementById("result");
let revision;
let agentID = new URLSearchParams(location.search).get("agent");
if (agentID) document.body.dataset.login += "&agent=" + encodeURIComponent(agentID);

async function load() {
  const data = await request("GET");
  agentID ??= data.config.primary_agent_id || "sre";
  const cfg = data.agents[agentID];
  if (!cfg) {apply.disabled=true; throw new Error("该 Agent 已删除，请返回列表。");}
  document.getElementById("agentHeading").textContent="Agent 管理 / "+cfg.name;
  revision = data.config.revision;
  if (model) {
    const current = cfg.active_model || (data.environment_model ? "env" : "");
    const options = Object.entries(data.config.models || {}).map(([id,p]) => new Option(p.name+" · "+p.provider,id));
    if (data.environment_model) options.unshift(new Option(data.environment_model+" · 环境配置","env"));
    if (!current) options.unshift(new Option(options.length ? "请选择模型" : "请先在模型管理中添加模型",""));
    model.replaceChildren(...options);
    model.value = current;
    model.onchange = () => {
      apply.disabled = !model.value || (model.value === current && !cfg.model_changes_pending);
    };
    model.onchange();
    result.textContent = cfg.model ? "当前使用 "+cfg.model+(cfg.model_changes_pending ? "，已保存的修改待启用。" : "") : "";
    return;
  }
  const skills = document.getElementById("agentSkills");
  skills.replaceChildren();
  for (const skill of data.skill_index) {
    const label = document.createElement("label"), check = document.createElement("input");
    check.type = "checkbox"; check.value = skill.name;
    check.checked = cfg.selected_skills == null || cfg.selected_skills.includes(skill.name);
    label.append(check,document.createTextNode(skill.name));
    label.title = skill.description;
    skills.append(label);
  }
  apply.disabled = !skills.childElementCount;
  if (apply.disabled) skills.textContent = "尚无已安装技能，请先到技能页面安装。";
}
form.onsubmit = async event => {
  event.preventDefault();
  const name = model?.selectedOptions[0]?.textContent;
  form.inert = true;
  try {
    if (model) {
      result.textContent = "正在验证模型连接…";
      await request("POST",{action:"activate",agent_id:agentID,id:model.value==="env"?"":model.value,revision},"/v1/dashboard/model");
    } else {
      const selected_skills = Array.from(form.querySelectorAll("input:checked"),c=>c.value);
      await request("POST",{action:"select_skills",agent_id:agentID,selected_skills,revision});
    }
    await load();
    result.textContent = model ? "已启用 "+name : "已保存技能选择";
  } catch (error) { result.textContent = error.message; }
  finally { form.inert = false; }
};
load().catch(error => { result.textContent = error.message; });
window.addEventListener("pageshow",event=>{if(event.persisted) location.reload();});
