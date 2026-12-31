import { useEffect, useState, type CSSProperties } from "react";

export function ErrorBox({ err }: { err: string | null }) {
  return err ? <div className="errorbox">{err}</div> : null;
}

export function useToast() {
  const [msg, setMsg] = useState<string | null>(null);
  useEffect(() => {
    if (!msg) return;
    const t = setTimeout(() => setMsg(null), 2500);
    return () => clearTimeout(t);
  }, [msg]);
  const toast = (m: string) => setMsg(m);
  const node = msg ? <div className="toast">{msg}</div> : null;
  return { toast, node };
}

export async function copy(text: string, toast: (m: string) => void) {
  try {
    await navigator.clipboard.writeText(text);
    toast("已复制到剪贴板");
  } catch {
    toast("复制失败");
  }
}

export const fmtTokens = (n: number) =>
  n >= 10000 ? `${(n / 10000).toFixed(1)}w` : String(n);

export const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));

const PROV_PALETTE: [string, string][] = [
  ["#1d4ed8", "#eff6ff"],
  ["#15803d", "#f0fdf4"],
  ["#b45309", "#fffbeb"],
  ["#6d28d9", "#f5f3ff"],
  ["#0e7490", "#ecfeff"],
  ["#be185d", "#fdf2f8"],
  ["#4d7c0f", "#f7fee7"],
  ["#a21caf", "#fdf4ff"],
];

// 按出现顺序分配互不重复的颜色，同一会话内每个 provider 颜色恒定
const provColorIdx = new Map<string, number>();

export function provStyle(name: string): CSSProperties {
  let i = provColorIdx.get(name);
  if (i === undefined) {
    const used = new Set(provColorIdx.values());
    i = 0;
    while (used.has(i % PROV_PALETTE.length) && i < PROV_PALETTE.length) i++;
    provColorIdx.set(name, i % PROV_PALETTE.length);
  }
  const [fg, bg] = PROV_PALETTE[i % PROV_PALETTE.length];
  return { color: fg, background: bg, border: `1px solid ${fg}33` };
}

export const maskSecret = (s: string) =>
  s.length <= 14 ? s : `${s.slice(0, 8)}······${s.slice(-4)}`;
