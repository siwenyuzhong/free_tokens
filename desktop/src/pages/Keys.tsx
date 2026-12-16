import { useEffect, useState } from "react";
import { ask } from "@tauri-apps/plugin-dialog";
import { api, BASE } from "../api";
import { ErrorBox, copy, fmtTokens, maskSecret, msg, useToast } from "../ui";
import type { APIKey } from "../types";

export default function Keys() {
  const [keys, setKeys] = useState<APIKey[]>([]);
  const [used, setUsed] = useState<Record<string, number>>({});
  const [reveal, setReveal] = useState<Record<number, boolean>>({});
  const [err, setErr] = useState<string | null>(null);
  const [name, setName] = useState("me");
  const [daily, setDaily] = useState("");
  const [newSecret, setNewSecret] = useState<string | null>(null);
  const { toast, node } = useToast();

  const refresh = () =>
    Promise.all([api<APIKey[]>("GET", "/admin/keys"), api<{ keys: { secret: string; used_today: number }[] }>("GET", "/admin/usage")])
      .then(([ks, u]) => {
        setKeys(ks ?? []);
        setUsed(Object.fromEntries((u?.keys ?? []).map((k) => [k.secret, k.used_today])));
      })
      .catch((e) => setErr(msg(e)));

  useEffect(() => {
    refresh();
  }, []);

  const add = async () => {
    setErr(null);
    try {
      const k = await api<APIKey>("POST", "/admin/keys", {
        name,
        daily_token_limit: daily ? Number(daily) : 0,
      });
      setNewSecret(k.secret);
      refresh();
    } catch (e) {
      setErr(msg(e));
    }
  };

  const revoke = async (id: number) => {
    const ok = await ask(`确定吊销密钥 #${id}？使用该 sk 的客户端会立即失效。`, { title: "吊销确认", kind: "warning" });
    if (!ok) return;
    setErr(null);
    try {
      await api("DELETE", `/admin/keys/${id}`);
      refresh();
    } catch (e) {
      setErr(msg(e));
    }
  };

  return (
    <>
      <div className="card pin">
        <h3>发放新 sk</h3>
        <ErrorBox err={err} />
        <div className="row">
          <input className="field" value={name} onChange={(e) => setName(e.target.value)} placeholder="名称" />
          <input
            className="field"
            style={{ width: 160 }}
            value={daily}
            onChange={(e) => setDaily(e.target.value.replace(/\D/g, ""))}
            placeholder="每日 token 预算，留空不限"
          />
          <button className="btn" onClick={add}>
            生成
          </button>
        </div>
        {newSecret && (
          <div className="row">
            <span className="mono">{newSecret}</span>
            <button className="btn small secondary" onClick={() => copy(newSecret, toast)}>
              复制 sk
            </button>
            <button
              className="btn small secondary"
              onClick={() => copy(`OPENAI_BASE_URL=${BASE}/v1\nOPENAI_API_KEY=${newSecret}`, toast)}
            >
              复制客户端环境变量
            </button>
          </div>
        )}
      </div>

      <div className="card">
        <h3>已有密钥</h3>
        <table>
          <thead>
            <tr>
              <th>#</th>
              <th>名称</th>
              <th>secret</th>
              <th>每日预算</th>
              <th>今日已用</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {keys.map((k) => (
              <tr key={k.id}>
                <td>{k.id}</td>
                <td>{k.name}</td>
                <td>
                  <span className="mono">{reveal[k.id] ? k.secret : maskSecret(k.secret)}</span>{" "}
                  <button
                    className="btn small secondary"
                    onClick={() => setReveal({ ...reveal, [k.id]: !reveal[k.id] })}
                  >
                    {reveal[k.id] ? "隐藏" : "显示"}
                  </button>{" "}
                  <button className="btn small secondary" onClick={() => copy(k.secret, toast)}>
                    复制
                  </button>
                </td>
                <td>{k.daily_token_limit ? fmtTokens(k.daily_token_limit) : "不限"}</td>
                <td>{fmtTokens(used[k.secret] ?? 0)}</td>
                <td>
                  <button className="btn small danger" onClick={() => revoke(k.id)}>
                    吊销
                  </button>
                </td>
              </tr>
            ))}
            {keys.length === 0 && (
              <tr>
                <td colSpan={6} className="muted">
                  还没有 sk，用上面的表单生成一个
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
      <div className="card">
        <h3>如何对接 FreeTokens</h3>
        <div className="muted" style={{ marginBottom: 10 }}>
          模型名：填「模型」页里任意一个（如 <span className="mono">auto</span>、<span className="mono">cmodel</span>、<span className="mono">free/big-pickle</span>），sk 用上面生成的。
        </div>
        <Snippet
          title="OpenAI 协议客户端（Cursor / opencode / 脚本）"
          text={`export OPENAI_BASE_URL=${BASE}/v1\nexport OPENAI_API_KEY=sk-ft-xxxx（换成你的 sk）`}
          toast={toast}
        />
        <Snippet
          title="Claude Code（Anthropic 协议）"
          text={`export ANTHROPIC_BASE_URL=${BASE}\nexport ANTHROPIC_AUTH_TOKEN=sk-ft-xxxx（换成你的 sk）\nexport ANTHROPIC_MODEL=<模型名>`}
          toast={toast}
        />
        <Snippet
          title="curl 快速验证"
          text={`curl -s ${BASE}/v1/chat/completions \\\n  -H "Authorization: Bearer sk-ft-xxxx" -H "Content-Type: application/json" \\\n  -d '{"model":"auto","messages":[{"role":"user","content":"你好"}],"stream":true}'`}
          toast={toast}
        />
      </div>
      {node}
    </>
  );
}

function Snippet({ title, text, toast }: { title: string; text: string; toast: (m: string) => void }) {
  return (
    <div style={{ marginBottom: 12 }}>
      <div className="row" style={{ marginBottom: 4, justifyContent: "space-between" }}>
        <span style={{ fontWeight: 600 }}>{title}</span>
        <button className="btn small secondary" onClick={() => copy(text, toast)}>
          复制
        </button>
      </div>
      <pre className="logline" style={{ background: "var(--bg)", border: "1px solid var(--line)", borderRadius: 6, padding: "8px 12px", overflowX: "auto" }}>
        {text}
      </pre>
    </div>
  );
}
