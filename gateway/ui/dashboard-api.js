async function request(method, body, path="/v1/dashboard", signal) {
  const res = await fetch(path, {method, signal, cache:"no-store", redirect:"error",
    headers:{"Content-Type":"application/json"},
    body:body && JSON.stringify(body)});
  if (res.status === 401) { location.replace(document.body.dataset.login || "login.html"); throw new Error("请重新登录"); }
  const result = await res.json();
  if (!res.ok) throw new Error(result.error || "请求失败");
  return result;
}

function ingressURL(id,stream) {
  const url = new URL(stream?"/v1/gateway/stream":"/v1/gateway/webhook",location.origin);
  if(id) url.searchParams.set("agent_id",id);
  if(stream) url.protocol = location.protocol==="https:"?"wss:":"ws:";
  return url.href;
}
async function copyAddress(address) {
  if(navigator.clipboard) {
    try {await navigator.clipboard.writeText(address);return true;} catch { /* Manual copy below. */ }
  }
  window.prompt("复制接入地址",address);
  return false;
}
