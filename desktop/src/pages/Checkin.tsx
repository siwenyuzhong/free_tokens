import { useEffect, useState } from "react";
import { api } from "../api";
import { ErrorBox, msg } from "../ui";
import type { CheckinRow, ConfigResp } from "../types";

export default function Checkin() {
  const [providers, setProviders] = useState<string[]>([]);
  const [only, setOnly] = useState("");
  const [force, setForce] = useState(false);
  const [rows, setRows] = useState<CheckinRow[] | null>(null);
  const [running, setRunning] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    api<ConfigResp>("GET", "/admin/config")
      .then((c) => {
        try {
          const ids: string[] = (JSON.parse(c.raw).providers ?? []).map((p: { id: string }) => p.id);
          setProviders(ids);
        } catch {
          /* 配置坏了由设置页处理 */
        }
      })
      .catch(() => {});
  }, []);

  const run = async () => {
    setRunning(true);
    setErr(null);
    setRows(null);
    try {
      setRows(await api<CheckinRow[]>("POST", "/admin/checkin", { provider: only, force }));
    } catch (e) {
      setErr(msg(e));
    } finally {
      setRunning(false);
    }
  };

  const color = (s: string) => (s === "ok" ? "ok" : s === "skip" ? "muted" : "err");

  return (
    <>
      <div className="card">
        <h3>手动签到</h3>
        <ErrorBox err={err} />
        <div className="row">
          <select className="field" value={only} onChange={(e) => setOnly(e.target.value)}>
            <option value="">全部 provider</option>
            {providers.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
          <label className="muted">
            <input type="checkbox" checked={force} onChange={(e) => setForce(e.target.checked)} /> force（今日已签也重新查询）
          </label>
          <button className="btn" disabled={running} onClick={run}>
            {running ? "签到中…" : "执行签到"}
          </button>
        </div>
        <div className="muted">
          网关每 30 分钟也会自动签到；这里只是立即触发一轮。验证码类签到不会自动破解，失败请去官方页面手动完成。
        </div>
      </div>

      {rows && (
        <div className="card">
          <h3>结果</h3>
          {rows.length === 0 ? (
            <span className="muted">没有匹配的账号（provider id 是否正确？）</span>
          ) : (
            <table>
              <thead>
                <tr>
                  <th>Provider</th>
                  <th>账号</th>
                  <th>状态</th>
                  <th>明细</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((r, i) => (
                  <tr key={i}>
                    <td>{r.provider}</td>
                    <td>{r.account}</td>
                    <td className={color(r.status)}>{r.status}</td>
                    <td className="muted">{r.detail}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}
    </>
  );
}
