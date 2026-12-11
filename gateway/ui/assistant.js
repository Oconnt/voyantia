const byID = id => document.getElementById(id);
const message = byID("message");
const model = byID("model");
const statusLine = byID("status");
const turns = [];
let busy = false;
let pending = null;

function element(tag, text, cls) {
  const node = document.createElement(tag);
  if (text) node.textContent = text;
  if (cls) node.className = cls;
  return node;
}
function updateControls() {
  byID("send").disabled = busy || !model.options.length || !message.value.trim();
  model.disabled = busy || !model.options.length;
}
function append(text, own = false) {
  byID("welcome").hidden = true;
  const block = element("div", text, "message " + (own ? "user" : "answer"));
  block.setAttribute("aria-label", own ? "你" : "系统 AI 助手");
  byID("messages").append(block);
  block.scrollIntoView({block:"nearest"});
  return block;
}
function remember(question, reply) {
  const turn = {question, reply: reply.slice(0, 12000)};
  turns.push(turn);
  while (turns.length > 10 || new Blob([JSON.stringify(turns)]).size > 96000) turns.shift();
  return turn;
}
function finishProposal(text) {
  if (!pending) return;
  pending.actions.remove();
  pending.secretBox?.remove();
  pending.receipt.textContent = text;
  pending.turn.reply += "\n" + text.slice(0, 3000);
  pending = null;
}
function showProposal(block, plan, turn) {
  const card = element("section", "", "proposal");
  const details = element("details");
  details.append(element("summary", "查看操作参数"), element("pre", plan.method + " " + plan.path + "\n" + JSON.stringify(plan.body, null, 2)));
  const body = plan.body;
  const target = plan.target || body.definition?.name || body.name || body.service || body.agent_id || body.backend || body.profile?.name || body.id;
  card.append(element("strong", target ? plan.label + " · " + target : plan.label), details);
  let secretBox, secretInput;
  if (plan.secret) {
    secretBox = element("label", plan.secret === "profile.api_key" ? "模型 API Key" : "Webhook 令牌");
    secretInput = element("input");
    secretInput.type = "password";
    secretInput.autocomplete = "off";
    secretInput.placeholder = "在此填写，仅在确认时提交给管理接口";
    secretBox.append(secretInput);
    card.append(secretBox);
  }
  const actions = element("div", "", "proposal-actions");
  const apply = element("button", "确认" + plan.label, "send");
  const dismiss = element("button", "取消");
  const receipt = element("p");
  receipt.setAttribute("role","status");
  actions.append(apply,dismiss);
  card.append(actions,receipt);
  block.append(card);
  pending = {actions,receipt,secretBox,turn};
  dismiss.onclick = () => finishProposal("已取消此操作。");
  apply.onclick = async () => {
    if (busy || !pending) return;
    const payload = structuredClone(body);
    if (secretInput?.value) {
      const [parent, key] = plan.secret.split(".");
      payload[parent][key] = secretInput.value.trim();
      secretInput.value = "";
    }
    busy = true;
    apply.disabled = dismiss.disabled = true;
    receipt.textContent = "正在提交…";
    updateControls();
    try {
      const result = await request(plan.method, payload, plan.path);
      finishProposal(plan.label + "成功。\n" + JSON.stringify(result, null, 2));
      if (body.definition && result.id) {
        const link = element("a", "打开工作流 ↗");
        link.href = "workflows.html?id=" + encodeURIComponent(result.id);
        card.append(link);
      }
    } catch (error) {
      finishProposal("提交结果：" + error.message + "。请核对当前状态后重试。");
    } finally {
      busy = false;
      updateControls();
    }
  };
  card.scrollIntoView({block:"nearest"});
}
async function loadModels() {
  const data = await request("GET");
  const defaultName = data.model || data.environment_model;
  if (defaultName) model.add(new Option("默认 · " + defaultName,""));
  for (const [id, p] of Object.entries(data.config.models || {})) {
    model.add(new Option(p.name + " · " + p.provider, id));
  }
  if (!model.options.length) statusLine.textContent = "请先在模型管理中保存一个模型，再返回此页。";
  updateControls();
}
for (const button of document.querySelectorAll("[data-example]")) {
  button.onclick = () => { message.value = button.dataset.example; updateControls(); message.focus(); };
}
if (document.referrer) {
  const previous = new URL(document.referrer);
  if (previous.origin === location.origin && previous.pathname.startsWith("/ui/") &&
      !["/ui/login.html","/ui/assistant.html"].includes(previous.pathname)) byID("back").href = previous.href;
}
message.oninput = updateControls;
message.onkeydown = event => {
  if (event.key === "Enter" && !event.shiftKey && !event.isComposing && event.keyCode !== 229) {
    event.preventDefault();
    if (!byID("send").disabled) byID("composer").requestSubmit();
  }
};
byID("composer").onsubmit = async event => {
  event.preventDefault();
  const question = message.value.trim();
  if (busy || !question || !model.options.length) return;
  if (new Blob([question]).size > 16384) {statusLine.textContent = "消息过长，请分段发送。";return;}
  finishProposal("已被后续指令替代。");
  busy = true;
  message.value = "";
  append(question, true);
  statusLine.textContent = "系统助手正在处理…";
  updateControls();
  try {
    const answer = await request("POST", {message:question,model_id:model.value,history:turns}, "/v1/dashboard/assistant/chat");
    const reply = answer.reply || answer.proposal?.label || "";
    const block = append(reply);
    const turn = remember(question, reply + (answer.proposal ? "（待确认）" : ""));
    if (answer.proposal) showProposal(block, answer.proposal, turn);
    statusLine.textContent = "";
  } catch (error) {
    statusLine.textContent = error.message;
    if (!message.value) message.value = question;
  } finally {
    busy = false;
    updateControls();
    message.focus({preventScroll:true});
  }
};
loadModels().catch(error => {statusLine.textContent = error.message;});
