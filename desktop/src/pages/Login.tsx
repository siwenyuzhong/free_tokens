import { useEffect, useRef, useState } from "react";
import { openUrl } from "@tauri-apps/plugin-opener";
import { api } from "../api";
import { ErrorBox, copy, msg, useToast } from "../ui";
import type { ConfigResp, LoginStatus, PoolRow } from "../types";

interface ProvMeta {
  id: string;
  kind: string;
}

export default function Login() {
  const [provs, setProvs] = useState<ProvMeta[]>([]);
  const [pid, setPid] = useState("");
  const [st, setSt] = useState<LoginStatus>({ state: "idle", account_index: 0, account_total: 0 });
  const [err, setErr] = useState<string | null>(null);
  const timer = useRef<number | null>(null);
  const { toast, node } = useToast();

  useEffect(() => {
    api<ConfigResp>("GET", "/admin/config")
      .then((c) => {
        try {
          const ps: ProvMeta[] = (JSON.parse(c.raw).providers ?? []).map((p: ProvMeta) => ({ id: p.id, kind: p.kind }));
          setProvs(ps);
          const first = ps.find((p) => p.kind === "workbuddy");
          if (first) setPid(first.id);
        } catch {
          /* ignore */
        }
      })
      .catch((e) => setErr(msg(e)));
  }, []);

  const stopPoll = () => {
    if (timer.current) {
      clearInterval(timer.current);
      timer.current = null;
    }
  };

  const poll = (provider: string) => {
    stopPoll();
    timer.current = window.setInterval(async () => {
      try {
        const s = await api<LoginStatus>("GET", `/admin/login/status?provider=${encodeURIComponent(provider)}`);
        setSt(s);
        if (s.state !== "pending") stopPoll();
      } catch {
        /* 网关重启等操作导致瞬时失败，忽略 */
      }
    }, 1500);
  };

  useEffect(() => stopPoll, []);

  const start = async () => {
    setErr(null);
    try {
      await api("POST", "/admin/login", { provider: pid });
      poll(pid);
    } catch (e) {
      setErr(msg(e));
    }
  };

  const cancel = async () => {
    stopPoll();
    try {
      await api("POST", "/admin/login/cancel", { provider: pid });
      setSt({ state: "error", detail: "已取消", account_index: 0, account_total: 0 });
    } catch (e) {
      setErr(msg(e));
    }
  };

  // 登录成功后 pool 里没有该 provider 时，需要重启一次才会纳入路由
  const [poolMissing, setPoolMissing] = useState(false);
  useEffect(() => {
    if (st.state === "success") {
      api<PoolRow[]>("GET", "/admin/pool")
        .then((rows) => setPoolMissing(!rows.some((r) => r.provider === pid)))
        .catch(() => {});
    }
  }, [st.state, pid]);

  const cur = provs.find((p) => p.id === pid);
  const isBrowserKind = cur?.kind === "workbuddy";
  const pill =
    st.state === "success" ? (
      <span className="pill ok">成功</span>
    ) : st.state === "pending" ? (
      <span className="pill warn">等待浏览器登录…{st.account_total > 1 ? `（账号 ${st.account_index}/${st.account_total}）` : ""}</span>
    ) : st.state === "expired" ? (
      <span className="pill warn">超时失效</span>
    ) : st.state === "error" ? (
      <span className="pill err">失败</span>
    ) : (
      <span className="pill idle">未开始</span>
    );

  return (
    <>
      <div className="card">
        <h3>浏览器授权登录</h3>
        <ErrorBox err={err} />
        <div className="row">
          <select className="field" value={pid} onChange={(e) => setPid(e.target.value)}>
            <option value="">选择 provider…</option>
            {provs.map((p) => (
              <option key={p.id} value={p.id}>
                {p.id}（{p.kind}）
              </option>
            ))}
          </select>
          <button className="btn" disabled={!pid || !isBrowserKind || st.state === "pending"} onClick={start}>
            开始登录
          </button>
          {st.state === "pending" && (
            <button className="btn secondary" onClick={cancel}>
              取消
            </button>
          )}
          {pill}
        </div>
        {cur && !isBrowserKind && (
          <div className="muted" style={{ marginBottom: 8 }}>
            {cur.kind} 类型的 provider 不走浏览器授权：
            {cur.kind === "qoder"
              ? " 在「设置」里维护 PAT（Qoder 网页创建），网关自动换票。"
              : cur.kind === "anthropic" || cur.kind === "openaiapp"
                ? " 在「设置」的 config.json 里填 api_key 即可，长期有效。"
                : " 无需登录操作。"}
          </div>
        )}

        {st.auth_url && st.state === "pending" && (
          <div className="row" style={{ alignItems: "flex-start" }}>
            <div className="mono" style={{ flex: 1, wordBreak: "break-all" }}>{st.auth_url}</div>
            <button className="btn small" onClick={() => openUrl(st.auth_url!)}>
              在浏览器打开
            </button>
            <button className="btn small secondary" onClick={() => copy(st.auth_url!, toast)}>
              复制
            </button>
          </div>
        )}

        {st.detail && <div className={st.state === "success" ? "ok" : "err"}>{st.detail}</div>}

        {st.state === "success" && (
          <div className="muted" style={{ marginTop: 8 }}>
            票据已持久化，之后到期前自动续期，无需再次登录。
            {poolMissing && " 该 provider 此前模型发现失败未进路由池，请到「网关」页点一次「重启网关」让它生效。"}
          </div>
        )}
      </div>

      <div className="card">
        <h3>各类 provider 的登录方式</h3>
        <table>
          <thead>
            <tr>
              <th>kind</th>
              <th>凭据</th>
              <th>如何获得</th>
            </tr>
          </thead>
          <tbody>
            <tr>
              <td><span className="tag" style={{ color: "#15803d", background: "#f0fdf4" }}>workbuddy</span></td>
              <td>浏览器授权票据（30 天，自动续期）</td>
              <td>本页「开始登录」→ 系统浏览器完成授权</td>
            </tr>
            <tr>
              <td><span className="tag" style={{ color: "#1d4ed8", background: "#eff6ff" }}>qoder</span></td>
              <td>PAT（个人访问令牌）</td>
              <td>Qoder 网页设置里创建，填到「设置」页 config.json 的 token 字段，全自动换票</td>
            </tr>
            <tr>
              <td><span className="tag" style={{ color: "#b45309", background: "#fffbeb" }}>openaiapp / anthropic</span></td>
              <td>API key</td>
              <td>厂商控制台创建，填到「设置」页 config.json 的 api_key 字段，长期有效</td>
            </tr>
          </tbody>
        </table>
        <div className="muted" style={{ marginTop: 8 }}>登录链接 5 分钟内有效；超时显示「expired」，重新点「开始登录」即可。</div>
      </div>
      {node}
    </>
  );
}
