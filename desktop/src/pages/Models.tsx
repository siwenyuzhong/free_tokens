import { useEffect, useState } from "react";
import { api } from "../api";
import { ErrorBox, copy, msg, provStyle, useToast } from "../ui";
import type { ModelRow } from "../types";

export default function Models() {
  const [rows, setRows] = useState<ModelRow[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [q, setQ] = useState("");
  const { toast, node } = useToast();

  useEffect(() => {
    api<ModelRow[]>("GET", "/admin/models")
      .then((d) => setRows(d ?? []))
      .catch((e) => setErr(msg(e)))
      .finally(() => setLoading(false));
  }, []);

  const shown = rows.filter(
    (r) => !q || r.model.includes(q) || r.provider.includes(q) || (r.display_name ?? "").includes(q),
  );

  return (
    <>
      <div className="card pin">
        <h3>可路由模型（{rows.length}）</h3>
        <ErrorBox err={err} />
        <div className="row" style={{ marginBottom: 0 }}>
          <input className="field" placeholder="过滤模型名 / provider" value={q} onChange={(e) => setQ(e.target.value)} />
        </div>
      </div>
      <div className="card">
        {loading ? (
          <span className="muted">正在向上游发现模型…</span>
        ) : (
          <table>
            <thead>
              <tr>
                <th>模型名（客户端填写）</th>
                <th>Provider</th>
                <th>上游显示名</th>
              </tr>
            </thead>
            <tbody>
              {shown.map((r) => (
                <tr key={r.provider + "/" + r.model}>
                  <td>
                    <span className="mono">{r.model}</span>{" "}
                    {(r.free || /(^|[/\-_:])free([/\-_:]|$|\))/i.test(r.model)) && (
                      <span className="tag" style={{ color: "#15803d", background: "#f0fdf4" }}>免费</span>
                    )}{" "}
                    <button className="btn small secondary" onClick={() => copy(r.model, toast)}>
                      复制
                    </button>
                  </td>
                  <td>
                    <span className="tag" style={provStyle(r.provider)}>{r.provider}</span>
                  </td>
                  <td className="muted">{r.display_name}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      {node}
    </>
  );
}
