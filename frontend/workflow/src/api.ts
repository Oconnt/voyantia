export const base = "/v1/dashboard/workflows";
async function request(
  method: string,
  path: string,
  body?: unknown,
  signal?: AbortSignal,
) {
  const response = await fetch(path, {
    method,
    signal,
    cache: "no-store",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (response.status === 401) {
    const next = new URLSearchParams(location.search);
    next.set("next", "workflows");
    location.replace("login.html?" + next);
    throw new Error("请重新登录");
  }
  if (!response.ok) {
    const data = await response.json();
    throw new Error(data.error || "请求失败");
  }
  return response;
}

export async function api<T>(
  method: string,
  path: string,
  body?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  return (await request(method, path, body, signal)).json();
}
