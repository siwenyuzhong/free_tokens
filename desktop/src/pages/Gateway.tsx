import { useEffect, useState } from "react";
import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
import { api } from "../api";
import { ErrorBox, msg } from "../ui";
import type { PoolRow } from "../types";

export default function Gateway() {
  const [pool, setPool] = useState<PoolRow[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [log, setLog] = useState<string[]>([]);

  const refresh = () =>
    api<PoolRow[]>("GET", "/admin/pool")
      .then((d) => setPool(d ?? []))
      .catch((e) => setErr(msg(e)));

  useEffect(() => {
    refresh();
    const t = setInterval(refresh, 5000);
    return () => clearInterval(t);
  }, []);

  useEffect(() => {
    const un = listen<{ stream: string; line: string }>("sidecar-log", (ev) => {
      const line = ev.payload.line.trimEnd();
      if (line) setLog((l) => [...l.slice(-299), line]);
    });
    const dn = listen("sidecar-down", () => {
      setLog((l) => [...l, "—— sidecar 进程已退出 ——"]);
      refresh();
    });
    return () => {
      un.then((f) => f());
      dn.then((f) => f());
    };
  }, []);

  const run = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    setErr(null);
    try {
      await fn();
      setTimeout(refresh, 1500);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <div className="card">
        <h3>网关进程</h3>
        <ErrorBox err={err} />
        <div className="row">
          <button className="btn" disabled={busy} onClick={() => run(() => invoke("restart_sidecar"))}>
            重启网关
          </button>
          <button
            className="btn danger"
            disabled={busy}
            onClick={() =>
              run(async () => {
                try {
                  await api("POST", "/admin/shutdown");
                } catch {
                  /* 进程退出后连接必然中断 */
                }
              })
            }
          >
            停止网关
          </button>
          <span className="muted">停止后可用「重启网关」拉起；配置修改后也需重启生效</span>
        </div>
      </div>

      <div className="card">
        <h3>账号池状态</h3>
        <table>
          <thead>
            <tr>
              <th>Provider</th>
              <th>账号</th>
              <th>状态</th>
            </tr>
          </thead>
          <tbody>
            {pool.map((p) => (
              <tr key={p.provider + "/" + p.account}>
                <td>{p.provider}</td>
                <td>{p.account}</td>
                <td>
                  {p.cooldown_until ? (
                    <span className="pill warn">
                      冷却至 {new Date(p.cooldown_until).toLocaleTimeString()}
                    </span>
                  ) : (
                    <span className="ok">健康</span>
                  )}
                </td>
              </tr>
            ))}
            {pool.length === 0 && (
              <tr>
                <td colSpan={3} className="muted">
                  没有可用的 provider（去「设置」检查配置，或先在「登录授权」完成浏览器登录再重启）
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>

      <div className="card">
        <h3>网关运行日志</h3>
        <div style={{ maxHeight: 260, overflow: "auto" }}>
          {log.length === 0 ? (
            <span className="muted">（暂无输出）</span>
          ) : (
            log.map((l, i) => (
              <div key={i} className={"logline" + (l.includes("error") || l.includes("failed") ? " err" : "")}>
                {l}
              </div>
            ))
          )}
        </div>
      </div>
    </>
  );
}
