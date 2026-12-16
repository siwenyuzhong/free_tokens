import { useEffect, useState, type ChangeEvent, type CSSProperties } from "react";
import { ask } from "@tauri-apps/plugin-dialog";
import { api } from "../api";
import { ErrorBox, copy, msg, provStyle, useToast } from "../ui";
import type { BalanceRow, LedgerEntry } from "../types";

const EMPTY = { vendor: "", base_url: "", model_id: "", api_key: "", note: "" };

const tdEllipsis: CSSProperties = {
  overflow: "hidden",
  textOverflow: "ellipsis",
  whiteSpace: "nowrap",
};

const shortKey = (s: string) => (s.length <= 8 ? s : `${s.slice(0, 8)}…`);

export default function Ledger() {
  const [rows, setRows] = useState<LedgerEntry[]>([]);
  const [bal, setBal] = useState<BalanceRow[]>([]);
  const [balLoading, setBalLoading] = useState(false);
  const [form, setForm] = useState({ ...EMPTY });
  const [editId, setEditId] = useState<number | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [reveal, setReveal] = useState<Record<number, boolean>>({});
  const { toast, node } = useToast();

  const refresh = () =>
    api<LedgerEntry[]>("GET", "/admin/ledger")
      .then((d) => setRows(d ?? []))
      .catch((e) => setErr(msg(e)));

  const refreshBalance = () => {
    setBalLoading(true);
    api<BalanceRow[]>("GET", "/admin/balance")
      .then((d) => setBal(d ?? []))
      .catch((e) => setErr(msg(e)))
      .finally(() => setBalLoading(false));
  };

  useEffect(() => {
    refresh();
    refreshBalance();
  }, []);

  const set = (k: keyof typeof EMPTY) => (e: ChangeEvent<HTMLInputElement>) =>
    setForm({ ...form, [k]: e.target.value });

  const submit = async () => {
    setErr(null);
    if (!form.vendor.trim() || !form.base_url.trim() || !form.model_id.trim() || !form.api_key.trim()) {
      setErr("厂商、base_url、model_id、sk 均为必填");
      return;
    }
    try {
      if (editId === null) await api("POST", "/admin/ledger", form);
      else await api("PUT", `/admin/ledger/${editId}`, form);
      setForm({ ...EMPTY });
      setEditId(null);
      refresh();
    } catch (e) {
      setErr(msg(e));
    }
  };

  const startEdit = (r: LedgerEntry) => {
    setEditId(r.id);
    setForm({ vendor: r.vendor, base_url: r.base_url, model_id: r.model_id, api_key: r.api_key, note: r.note });
    setErr(null);
  };

  const remove = async (r: LedgerEntry) => {
    const ok = await ask(`确定删除「${r.vendor} / ${r.model_id}」这条账本记录？`, {
      title: "删除确认",
      kind: "warning",
    });
    if (!ok) return;
    setErr(null);
    try {
      await api("DELETE", `/admin/ledger/${r.id}`);
      if (editId === r.id) {
        setEditId(null);
        setForm({ ...EMPTY });
      }
      refresh();
    } catch (e) {
      setErr(msg(e));
    }
  };

  return (
    <>
      <div className="card">
        <div className="row" style={{ justifyContent: "space-between", marginBottom: 8 }}>
          <h3 style={{ margin: 0 }}>Provider 积分剩余</h3>
          <button className="btn small secondary" disabled={balLoading} onClick={refreshBalance}>
            {balLoading ? "查询中…" : "刷新"}
          </button>
        </div>
        {bal.length === 0 && !balLoading && <span className="muted">暂无 provider</span>}
        <div className="row" style={{ gap: 12, flexWrap: "wrap", alignItems: "stretch" }}>
          {bal.map((b) => (
            <div
              key={b.provider + "/" + b.account}
              style={{ flex: 1, minWidth: 200, border: "1px solid var(--line)", borderRadius: 8, padding: "10px 14px" }}
            >
              <div className="row" style={{ marginBottom: 6, justifyContent: "space-between" }}>
                <span className="tag" style={provStyle(b.provider)}>{b.provider}</span>
                <span className="muted" style={{ fontSize: 12 }}>{b.account}</span>
              </div>
              {b.state === "ok" ? (
                <>
                  <div style={{ fontSize: 20, fontWeight: 700 }}>
                    {Math.round(b.remaining)} <span className="muted" style={{ fontSize: 13, fontWeight: 400 }}>/ {Math.round(b.total)} {b.unit}</span>
                  </div>
                  <div style={{ height: 6, background: "var(--bg)", border: "1px solid var(--line)", borderRadius: 999, marginTop: 6, overflow: "hidden" }}>
                    <div
                      style={{
                        height: "100%",
                        width: `${b.total > 0 ? Math.min(100, (b.used / b.total) * 100) : 0}%`,
                        background: "var(--accent)",
                      }}
                    />
                  </div>
                  <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
                    已用 {Math.round(b.used)}（{b.total > 0 ? Math.round((b.used / b.total) * 100) : 0}%）{b.detail ? ` · ${b.detail}` : ""}
                  </div>
                </>
              ) : b.state === "error" ? (
                <div className="err" style={{ fontSize: 13 }} title={b.detail}>查询失败：{b.detail}</div>
              ) : (
                <div className="muted" style={{ fontSize: 13 }}>{b.detail || "该上游未开放余额查询接口"}</div>
              )}
            </div>
          ))}
        </div>
      </div>

      <div className="card pin">
        <h3>{editId === null ? "添加厂商条目" : `编辑条目 #${editId}`}</h3>
        <ErrorBox err={err} />
        <div className="row">
          <input className="field" value={form.vendor} onChange={set("vendor")} placeholder="厂商（如 OpenRouter）" />
          <input className="field" style={{ flex: 2 }} value={form.base_url} onChange={set("base_url")} placeholder="base_url（如 https://openrouter.ai/api/v1）" />
          <input className="field" value={form.model_id} onChange={set("model_id")} placeholder="model_id（如 free/qwen3-coder）" />
        </div>
        <div className="row">
          <input className="field" style={{ flex: 2 }} value={form.api_key} onChange={set("api_key")} placeholder="sk（厂商 API Key）" />
          <input className="field" style={{ flex: 2 }} value={form.note} onChange={set("note")} placeholder="备注（可选）" />
          <button className="btn" onClick={submit}>{editId === null ? "添加" : "保存"}</button>
          {editId !== null && (
            <button
              className="btn secondary"
              onClick={() => {
                setEditId(null);
                setForm({ ...EMPTY });
              }}
            >
              取消
            </button>
          )}
        </div>
      </div>

      <div className="card">
        <h3>Token 账本</h3>
        <table style={{ tableLayout: "fixed", width: "100%" }}>
          <colgroup>
            <col style={{ width: 36 }} />
            <col style={{ width: 100 }} />
            <col />
            <col style={{ width: "20%" }} />
            <col style={{ width: 220 }} />
            <col style={{ width: "12%" }} />
            <col style={{ width: 110 }} />
          </colgroup>
          <thead>
            <tr>
              <th>#</th>
              <th>厂商</th>
              <th>base_url</th>
              <th>model_id</th>
              <th>sk</th>
              <th>备注</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.id}>
                <td>{r.id}</td>
                <td style={tdEllipsis} title={r.vendor}>{r.vendor}</td>
                <td style={tdEllipsis} title={r.base_url}>
                  <span className="mono">{r.base_url}</span>
                </td>
                <td style={tdEllipsis} title={r.model_id}>
                  <span className="mono">{r.model_id}</span>
                </td>
                <td style={{ whiteSpace: "nowrap" }}>
                  <span
                    className="mono"
                    style={{ display: "inline-block", maxWidth: 92, overflow: "hidden", textOverflow: "ellipsis", verticalAlign: "bottom" }}
                    title={r.api_key}
                  >
                    {reveal[r.id] ? r.api_key : shortKey(r.api_key)}
                  </span>{" "}
                  <button className="btn small secondary" onClick={() => setReveal({ ...reveal, [r.id]: !reveal[r.id] })}>
                    {reveal[r.id] ? "隐藏" : "显示"}
                  </button>{" "}
                  <button className="btn small secondary" onClick={() => copy(r.api_key, toast)}>
                    复制
                  </button>
                </td>
                <td className="muted" style={tdEllipsis} title={r.note}>{r.note}</td>
                <td style={{ whiteSpace: "nowrap" }}>
                  <button className="btn small secondary" onClick={() => startEdit(r)}>
                    编辑
                  </button>{" "}
                  <button className="btn small danger" onClick={() => remove(r)}>
                    删除
                  </button>
                </td>
              </tr>
            ))}
            {rows.length === 0 && (
              <tr>
                <td colSpan={7} className="muted">
                  还没有记录，用上面的表单添加第一个厂商的 baseurl / modelid / sk
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
      {node}
    </>
  );
}
