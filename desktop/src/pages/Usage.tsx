import { useEffect, useState } from "react";
import { api } from "../api";
import { ErrorBox, fmtTokens, maskSecret, msg, provStyle } from "../ui";
import type { RequestLog, UsageResp } from "../types";

export default function Usage() {
  const [data, setData] = useState<UsageResp | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [sel, setSel] = useState<string | null>(null);
  const [logs, setLogs] = useState<RequestLog[] | null>(null);
  const [logsErr, setLogsErr] = useState<string | null>(null);

  useEffect(() => {
    api<UsageResp>("GET", "/admin/usage")
      .then(setData)
      .catch((e) => setErr(msg(e)));
  }, []);

  const pickDay = async (day: string) => {
    if (sel === day) {
      setSel(null);
      setLogs(null);
      return;
    }
    setSel(day);
    setLogs(null);
    setLogsErr(null);
    try {
      const rows = await api<RequestLog[]>("GET", "/admin/logs?kind=request&limit=2000&offset=0");
      setLogs((rows ?? []).filter((r) => r.ts.slice(0, 10) === day));
    } catch (e) {
      setLogsErr(msg(e));
    }
  };

  const max = Math.max(1, ...(data?.daily ?? []).map((d) => d.tokens));

  return (
    <>
      <div className="card pin">
        <h3>近 14 天 token 消耗<span className="muted" style={{ fontWeight: 400, fontSize: 12 }}>（点击柱子查看当天明细）</span></h3>
        <ErrorBox err={err} />
        {data && (
          <>
            <div className="bars">
              {(data.daily ?? []).map((d) => (
                <div
                  key={d.day}
                  className={"bar" + (sel === d.day ? " sel" : "")}
                  title={`${d.day}  ${d.reqs} 次请求 / ${fmtTokens(d.tokens)} tokens`}
                  onClick={() => pickDay(d.day)}
                  style={{ height: `${Math.round((d.tokens / max) * 120)}px` }}
                />
              ))}
            </div>
            <div className="bar-labels">
              {(data.daily ?? []).map((d) => (
                <span key={d.day} className={sel === d.day ? "sel" : ""} onClick={() => pickDay(d.day)}>
                  {d.day.slice(5)}
                </span>
              ))}
            </div>
          </>
        )}
      </div>

      {sel && (
        <div className="card">
          <h3>{sel} 明细</h3>
          <ErrorBox err={logsErr} />
          {!logs ? (
            <span className="muted">加载中…</span>
          ) : logs.length === 0 ? (
            <span className="muted">当天没有请求记录</span>
          ) : (
            <>
              <div className="muted" style={{ marginBottom: 8 }}>
                共 {logs.length} 次请求 / {fmtTokens(logs.reduce((a, r) => a + r.prompt_tokens + r.completion_tokens, 0))} tokens
              </div>
              <table>
                <thead>
                  <tr>
                    <th>时间</th>
                    <th>Provider</th>
                    <th>模型</th>
                    <th>sk</th>
                    <th>状态</th>
                    <th>tokens</th>
                  </tr>
                </thead>
                <tbody>
                  {logs.map((r) => (
                    <tr key={r.id}>
                      <td>{r.ts.slice(11, 16)}</td>
                      <td>
                        <span className="tag" style={provStyle(r.provider)}>{r.provider}</span>
                      </td>
                      <td className="mono">{r.model}</td>
                      <td className="mono muted">{maskSecret(r.key_secret)}</td>
                      <td className={r.status.startsWith("ok") ? "ok" : "err"}>{r.status}</td>
                      <td>{fmtTokens(r.prompt_tokens + r.completion_tokens)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </>
          )}
        </div>
      )}

      <div className="card">
        <h3>各 sk 今日用量</h3>
        <table>
          <thead>
            <tr>
              <th>名称</th>
              <th>secret</th>
              <th>今日 tokens</th>
              <th>预算</th>
            </tr>
          </thead>
          <tbody>
            {(data?.keys ?? []).map((k) => (
              <tr key={k.id}>
                <td>{k.name}</td>
                <td className="mono">{k.secret.slice(0, 14)}…</td>
                <td>{fmtTokens(k.used_today)}</td>
                <td>{k.daily_token_limit ? fmtTokens(k.daily_token_limit) : "不限"}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </>
  );
}
