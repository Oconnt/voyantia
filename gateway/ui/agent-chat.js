const el = id => document.getElementById(id);
const agentID = new URLSearchParams(location.search).get("agent");
let agentName, pending;
const history = [];
if (agentID) document.body.dataset.login += "&agent=" + encodeURIComponent(agentID);

function inline(node,text) {
  for (const token of text.split(/(\x60[^\x60\n]+\x60|\*\*[^*\n]+\*\*)/g)) {
    const code = token.startsWith("`") && token.endsWith("`") && token.length > 2;
    const bold = token.startsWith("**") && token.endsWith("**") && token.length > 4;
    if (!code && !bold) { node.append(document.createTextNode(token)); continue; }
    const span = document.createElement(code ? "code" : "strong");
    span.textContent = code ? token.slice(1,-1) : token.slice(2,-2);
    node.append(span);
  }
}
function renderReply(node,text) {
  const lines = text.split(/\r?\n/);
  let list, paragraph;
  for (let i=0;i<lines.length;i++) {
    const line = lines[i];
    if (/^\s*```/.test(line)) {
      const pre=document.createElement("pre"), code=document.createElement("code"), body=[];
      while (++i<lines.length && !/^\s*```/.test(lines[i])) body.push(lines[i]);
      code.textContent=body.join("\n"); pre.append(code); node.append(pre);
    } else if (/^#{1,6}\s/.test(line)) {
      const heading=document.createElement("h3"); inline(heading,line.replace(/^#+\s+/,"")); node.append(heading);
    } else if (/^\s*(?:[-*]|\d+\.)\s+/.test(line)) {
      const tag=/^\s*\d/.test(line)?"ol":"ul";
      if(list?.localName!==tag){list=document.createElement(tag);node.append(list);}
      const item=document.createElement("li");inline(item,line.replace(/^\s*(?:[-*]|\d+\.)\s+/,""));list.append(item);paragraph=null;continue;
    } else if(line.trim()){
      if(!paragraph){paragraph=document.createElement("p");node.append(paragraph);}else paragraph.append(document.createElement("br"));
      inline(paragraph,line);list=null;continue;
    }
    list=null;paragraph=null;
  }
  const copy=document.createElement("button");copy.className="copy";copy.textContent="复制回复";
  copy.onclick=async()=>{try{await navigator.clipboard.writeText(text);copy.textContent="已复制";}catch{el("status").textContent="请选中回复文本后复制。";}};
  node.append(copy);
}
function appendMessage(author,text,own) {
  el("welcome").hidden=true;
  const block=document.createElement("div");
  block.className="message "+(own?"own":"answer");
  block.setAttribute("aria-label",author);
  if(own) block.textContent=text; else renderReply(block,text);
  el("messages").append(block);
  block.scrollIntoView({block:own?"end":"start"});
  return block;
}
function controls(){
  el("send").disabled=!agentName || !el("question").value.trim();
  el("send").hidden=!!pending;el("stop").hidden=!pending;
  el("clear").disabled=!!pending || !history.length;
}
function resize(){
  const box=el("question");box.style.height="auto";box.style.height=box.scrollHeight+"px";
}
function navigation(open){
  document.body.classList.toggle("nav-open",open);
  el("menu").setAttribute("aria-expanded",String(open));
}
el("menu").onclick=()=>navigation(!document.body.classList.contains("nav-open"));
document.addEventListener("click",event=>{if(!event.target.closest("#sidebar,#menu")) navigation(false);});
document.addEventListener("keydown",event=>{if(event.key==="Escape") navigation(false);});
async function loadAgent(){
  const data=await request("GET");
  for(const [id,row] of Object.entries(data.agents).sort(([,a],[,b])=>a.name.localeCompare(b.name))){
    const link=document.createElement("a");link.href="agent-chat.html?agent="+encodeURIComponent(id);link.textContent=row.name;
    if(id===agentID) link.setAttribute("aria-current","page");el("agents").append(link);
  }
  const row=data.agents[agentID];
  if(!row) throw new Error("Agent 不存在，请返回列表。");
  el("name").textContent=row.name;document.title=row.name+" · Voyantia";
  if(!row.model) throw new Error("请先在此 Agent 的模型配置页启用模型。");
  el("model").textContent=row.model;agentName=row.name;el("status").textContent="";
  controls();
  if(matchMedia("(min-width:701px)").matches) el("question").focus();
}
el("question").oninput=()=>{resize();controls();};
el("question").onkeydown=event=>{
  if(event.key==="Enter" && !event.isComposing && event.keyCode!==229 && !event.shiftKey){
    event.preventDefault();if(!pending && !el("send").disabled) el("composer").requestSubmit();
  }
};
el("clear").onclick=()=>{
  navigation(false);history.length=0;el("messages").replaceChildren();el("welcome").hidden=false;
  el("status").textContent=el("question").value="";resize();controls();el("question").focus();
};
el("stop").onclick=()=>pending?.abort();
el("composer").onsubmit=async event=>{
  event.preventDefault();
  const message=el("question").value.trim();
  if(pending || !agentName || !message)return;
  if(new TextEncoder().encode(message).length>16384){el("status").textContent="消息过长，请分段发送。";return;}
  pending=new AbortController();el("question").value="";resize();controls();
  const block=appendMessage("你",message,true);el("status").textContent="正在等待 "+agentName+" 回复…";
  try{
    const response=await request("POST",{message,history},"/v1/dashboard/agents/"+encodeURIComponent(agentID)+"/chat",pending.signal);
    appendMessage(agentName,response.reply,false);
    history.push({question:message,reply:response.reply});
    while(history.length>10 || new Blob([JSON.stringify(history)]).size>131072)history.shift();
    el("status").textContent="";
  }catch(error){
    if(!el("question").value){block.remove();el("question").value=message;resize();}
    el("welcome").hidden=!!el("messages").childElementCount;
    el("status").textContent=error.name==="AbortError"?"已停止回复":error.message;
  }finally{pending=null;controls();}
};
loadAgent().catch(error=>{el("status").textContent=error.message;});
window.addEventListener("pageshow",event=>{if(event.persisted) location.reload();});
