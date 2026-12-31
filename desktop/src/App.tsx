import React, { useEffect, useState } from "react";
import { invoke } from "@tauri-apps/api/core";
import { health } from "./api";
import { ErrorBoundary } from "./ErrorBoundary";
import { msg, useToast } from "./ui";
import Gateway from "./pages/Gateway";
import Keys from "./pages/Keys";
import Models from "./pages/Models";
import Ledger from "./pages/Ledger";
import Checkin from "./pages/Checkin";
import Login from "./pages/Login";
import Usage from "./pages/Usage";
import Logs from "./pages/Logs";
import Settings from "./pages/Settings";

const PAGES: { key: string; label: string; el: React.FC }[] = [
  { key: "gateway", label: "网关", el: Gateway },
  { key: "keys", label: "密钥", el: Keys },
  { key: "models", label: "模型", el: Models },
  { key: "ledger", label: "Token账本", el: Ledger },
  { key: "checkin", label: "签到", el: Checkin },
  { key: "login", label: "登录授权", el: Login },
  { key: "usage", label: "用量", el: Usage },
  { key: "logs", label: "日志", el: Logs },
  { key: "settings", label: "设置", el: Settings },
];

export default function App() {
  const [page, setPage] = useState("gateway");
  const [up, setUp] = useState<boolean | null>(null);
  const { toast, node: toastNode } = useToast();

  useEffect(() => {
    let stop = false;
    const tick = async () => {
      const ok = await health();
      if (!stop) setUp(ok);
    };
    tick();
    const t = setInterval(tick, 3000);
    return () => {
      stop = true;
      clearInterval(t);
    };
  }, []);

  const Cur = PAGES.find((p) => p.key === page)!.el;
  return (
    <ErrorBoundary>
    <>
      <div className="sidebar">
        <div className="logo">
          <img src="/freetokens_coins.png" alt="" />
          FreeTokens
        </div>
        {PAGES.map((p) => (
          <button
            key={p.key}
            className={"nav-item" + (page === p.key ? " active" : "")}
            onClick={() => setPage(p.key)}
          >
            {p.label}
          </button>
        ))}
      </div>
      <div className="main">
        <div className="topbar">
          <span className={"dot " + (up ? "ok" : "err")} />
          <span className="muted">
            {up === null ? "连接中…" : up ? "网关运行中 · 127.0.0.1:3456" : "网关未运行"}
          </span>
          <span className="spacer" />
          <button
            className="btn secondary small light-btn"
            title="隐藏窗口与 Dock 图标，只保留顶部菜单栏图标；点击菜单栏图标可启动/关闭网关、签到、退出"
            onClick={() => invoke("enter_light_mode").catch((e) => toast(msg(e)))}
          >
            <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
              <rect x="4" y="3" width="16" height="4" rx="1.5" />
              <circle cx="16.5" cy="5" r="0.5" fill="currentColor" />
              <path d="M12 20v-8m0 0l-3.5 3.5M12 12l3.5 3.5" />
            </svg>
            轻量模式
          </button>
        </div>
        <div className="content">
          <Cur />
        </div>
      </div>
      {toastNode}
    </>
    </ErrorBoundary>
  );
}
