import { useEffect, useState } from "react";
import { invoke } from "@tauri-apps/api/core";
import { open } from "@tauri-apps/plugin-dialog";
import { api } from "../api";
import { ErrorBox, msg, useToast } from "../ui";
import type { ConfigResp } from "../types";

export default function Settings() {
  const [cfg, setCfg] = useState<ConfigResp | null>(null);
  const [raw, setRaw] = useState("");
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [version, setVersion] = useState("");
  const { toast, node } = useToast();

  const refresh = () =>
    api<ConfigResp>("GET", "/admin/config")
      .then((c) => {
        setCfg(c);
        setRaw(c.raw);
      })
      .catch((e) => setErr(msg(e)));

  useEffect(() => {
    refresh();
    invoke<string>("app_version").then(setVersion).catch(() => {});
  }, []);

  const save = async () => {
    setErr(null);
    setBusy(true);
    try {
      await api("PUT", "/admin/config", { raw });
      toast("已保存，重启网关后生效");
    } catch (e) {
      setErr(msg(e));
    } finally {
      setBusy(false);
    }
  };

  const restart = async () => {
    setErr(null);
    setBusy(true);
    try {
      await invoke("restart_sidecar");
      toast("网关已重启");
      setTimeout(refresh, 1500);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const importCfg = async () => {
    setErr(null);
    const picked = await open({
      multiple: false,
      filters: [{ name: "config.json", extensions: ["json"] }],
    });
    if (!picked) return;
    setBusy(true);
    try {
      const path = await invoke<string>("import_config", { src: picked });
      toast(`已导入到 ${path}，正在重启网关…`);
      await invoke("restart_sidecar");
      setTimeout(refresh, 1800);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <div className="card">
        <h3>config.json</h3>
        <ErrorBox err={err} />
        <div className="row muted">
          文件位置：<span className="mono">{cfg?.path}</span>
          {cfg && <>　·　修改于 {new Date(cfg.mtime).toLocaleString()}</>}
        </div>
        <textarea className="field" value={raw} onChange={(e) => setRaw(e.target.value)} spellCheck={false} />
        <div className="row" style={{ marginTop: 12 }}>
          <button className="btn" disabled={busy || raw === cfg?.raw} onClick={save}>
            保存配置
          </button>
          <button className="btn secondary" disabled={busy} onClick={restart}>
            重启网关
          </button>
        </div>
        <div className="muted">
          保存前会做结构校验（provider id/kind 非空、无重复 id），非法内容会被拒绝、不会损坏原文件。PAT、api_key 等凭据都填在这里。
        </div>
      </div>

      <div className="card">
        <h3>从 CLI 导入</h3>
        <div className="row">
          <button className="btn secondary" disabled={busy} onClick={importCfg}>
            选择项目里的 config.json 导入
          </button>
        </div>
        <div className="muted">
          会把该 config.json 与同目录的 SQLite 数据库（sk、签到史、WorkBuddy/Qoder 票据）复制到应用数据目录并接管。
          导入前请先停掉 CLI 的 serve，否则 WAL 文件里可能还有未落盘的数据。原文件不会被修改。
        </div>
      </div>

      <div className="card">
        <h3>关于</h3>
        <div className="row muted">
          版本号：<span className="mono">{version || "…"}</span>
        </div>
      </div>
      {node}
    </>
  );
}
