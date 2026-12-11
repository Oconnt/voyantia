const form = document.getElementById("signin");
const credential = document.getElementById("credential");
const notice = document.getElementById("notice");
form.onsubmit = async event => {
  event.preventDefault();
  const button = form.querySelector("button");
  button.disabled = true;
  notice.textContent = "正在验证…";
  try {
    const response = await fetch("/v1/dashboard/login", {
      method:"POST", redirect:"error", headers:{Authorization:"Bearer " + credential.value.trim()}
    });
    if (!response.ok) throw new Error(response.status === 401 ? "令牌无效或缺少管理权限。" : "登录服务暂不可用，请重试。");
    credential.value = "";
    const params=new URLSearchParams(location.search);
    const requested=params.get("next"), agent=params.get("agent");
    const next=requested==="agent-ingress" ? "gateway" : requested;
    const incident=params.get("id");
    if (next==="workflows") {
      const mode = params.get("new");
      location.replace("workflows.html" + (/^[a-zA-Z0-9]{16,64}$/.test(incident || "") ? "?id="+encodeURIComponent(incident) : mode==="1" ? "?new=1" : ""));
      return;
    }
    if (next==="incidents" && /^[a-f0-9]{64}$/.test(incident || "")) { location.replace("incidents.html?id="+incident); return; }
    location.replace(["incidents","agent-model","agent-skills","gateway","agent-chat","assistant"].includes(next) ? next + ".html" + (agent ? "?agent="+encodeURIComponent(agent) : "") : "./");
  } catch (error) {
    notice.textContent = error.message;
  } finally {
    button.disabled = false;
  }
};
