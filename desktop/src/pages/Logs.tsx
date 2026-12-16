import { useEffect, useState } from "react";
import { api } from "../api";
import { ErrorBox, fmtTokens, msg } from "../ui";
import type { CheckinLog, RequestLog } from "../types";

const PAGE = 50;

export default function Logs() {
  const [kind, setKind] = useState<"request" | "checkin">("request");
  const [offset, setOffset] = useState(0);
  const [req, setReq] = useState<RequestLog[]>([]);
  const [chk, setChk] = useState<CheckinLog[]>([]);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    api<RequestLog[] | CheckinLog[]>("GET", `/admin/logs?kind=${kind}&limit=${PAGE}&offset=${offset}`)
      .then((r) => (kind === "request" ? setReq((r ?? []) as RequestLog[]) : setChk((r ?? []) as CheckinLog[])))
      .catch((e) => setErr(msg(e)));
  }, [kind, offset]);

  const full = (kind === "request" ? req.length : chk.length) === PAGE;

  return (
    <>
      <div className="card pin">
        <h3>历史日志</h3>
        <ErrorBox err={err} />
        <div className="row" style={{ marginBottom: 0 }}>
          <button className={"btn small" + (kind === "request" ? "" : " secondary")} onClick={() => { setKind("request"); setOffset(0); }}>
            请求日志
          </button>
          <button className={"btn small" + (kind === "checkin" ? "" : " secondary")} onClick={() => { setKind("checkin"); setOffset(0); }}>
            签到日志
          </button>
          <span className="spacer" />
          <button className="btn small secondary" disabled={offset === 0} onClick={() => setOffset((o) => Math.max(0, o - PAGE))}>
            上一页
          </button>
          <button className="btn small secondary" disabled={!full} onClick={() => setOffset((o) => o + PAGE)}>
            下一页
          </button>
        </div>
      </div>

      <div className="card">
      {kind === "request" ? (
        <table>
          <thead>
            <tr>
              <th>时间</th>
              <th>sk</th>
              <th>provider/账号</th>
              <th>模型</th>
              <th>状态</th>
              <th>tokens</th>
            </tr>
          </thead>
          <tbody>
            {req.map((r) => (
              <tr key={r.id}>
                <td className="muted">{new Date(r.ts).toLocaleString()}</td>
                <td className="mono">{r.key_secret.slice(0, 12)}…</td>
                <td>{r.provider}/{r.account}</td>
                <td>{r.model}</td>
                <td className={r.status.startsWith("error") ? "err" : "ok"}>{r.status}</td>
                <td>{fmtTokens(r.prompt_tokens + r.completion_tokens)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : (
        <table>
          <thead>
            <tr>
              <th>时间</th>
              <th>provider/账号</th>
              <th>状态</th>
              <th>明细</th>
            </tr>
          </thead>
          <tbody>
            {chk.map((r) => (
              <tr key={r.id}>
                <td className="muted">{new Date(r.ts).toLocaleString()}</td>
                <td>{r.provider}/{r.account}</td>
                <td className={r.status === "ok" ? "ok" : r.status === "skip" ? "muted" : "err"}>{r.status}</td>
                <td className="muted">{r.detail}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      </div>
    </>
  );
}
