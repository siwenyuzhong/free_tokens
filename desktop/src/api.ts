import { invoke } from "@tauri-apps/api/core";

export const BASE = "http://127.0.0.1:3456";

let tokenP: Promise<string> | null = null;
export const adminToken = () => (tokenP ??= invoke<string>("get_admin_token"));

export async function api<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {
    Authorization: `Bearer ${await adminToken()}`,
  };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  let resp: Response;
  try {
    resp = await fetch(BASE + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
  } catch {
    throw new Error("网关未运行（127.0.0.1:3456 连不上）");
  }
  const text = await resp.text();
  if (!resp.ok) {
    let msg = text;
    try {
      msg = JSON.parse(text).error?.message ?? text;
    } catch {
      /* plain body */
    }
    if (/bad admin token/.test(msg)) {
      msg =
        "127.0.0.1:3456 被另一个网关进程占用（如 CLI ./freetokens serve 或另一个 App 实例），本 App 的 sidecar 没能启动。请先停掉占用进程，再到「网关」页点「重启网关」。";
    }
    throw new Error(msg || `HTTP ${resp.status}`);
  }
  if (!text) return null as T;
  try {
    return JSON.parse(text) as T;
  } catch {
    throw new Error(`网关返回了无法解析的响应（${path}）`);
  }
}

export async function health(): Promise<boolean> {
  try {
    return (await fetch(BASE + "/healthz")).ok;
  } catch {
    return false;
  }
}
