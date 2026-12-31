# Copher Freetokens sidebar 面板 vs free_tokens 同步性审计

日期：2026-12-28

## 结论

**不同步。** 后端二进制单向同源（sidecar 由 free_tokens 源码编译），但运行时数据、前端页面各自独立。

## 1. 运行时数据：两套，互不相通

| | Copher Freetokens app 内嵌 sidecar | free_tokens 项目目录 |
|---|---|---|
| 进程 | PID 34604，`freetokens serve -config ~/Library/Application Support/com.copher.desktop/freetokens/config.json`，12-25 起持续运行 | 无运行中进程 |
| 配置 | `~/Library/Application Support/com.copher.desktop/freetokens/config.json`（2501 B，12-24 13:21） | `/Users/chenweiyong/ai_ideas/free_tokens/config.json`（2174 B，12-23 16:45） |
| 数据库 | 同目录 `freetokens.db` 13,524,992 B（WAL 3.4 MB，12-28 11:00 仍在写） | `free_tokens/freetokens.db` 118,784 B（12-23 16:45 后未变） |
| listen / db_path | `127.0.0.1:3456` / 相对 `freetokens.db` | `127.0.0.1:3456` / 相对 `freetokens.db` |

两边配置里 `db_path` 都是相对路径，但工作目录不同，所以落到两个不同的数据库文件。
在任一边改 provider / 密钥 / 额度，不会同步到另一边。

## 2. 后端二进制：单向同源

- `copher/desktop/scripts/prepare-sidecar.mjs:68-82`：从相邻目录 `../free_tokens`（可用 `FREE_TOKENS_DIR` 覆盖）执行 `go build ./cmd/freetokens` 生成 sidecar。
- `copher/desktop/src-tauri/binaries/freetokens-aarch64-apple-darwin`：17,671,650 B，12-24 13:24；与 `/Applications/Copher Freetokens.app/Contents/MacOS/freetokens` 字节数和时间一致。
- 即当前 app 内的网关是 12-24 那一刻 free_tokens 源码的编译产物。free_tokens 的 Go 侧后续改动不会热更新，需重新 `prepare-sidecar` + 打包。
- `free_tokens/freetokens-scnet`（16,771,346 B，12-24 09:14）比 sidecar 更旧。

## 3. 前端面板：已分叉

- sidebar「Freetokens」面板：`copher/web/src/components/freetokens/`，6 个标签页：网关、密钥、模型、签到、登录授权、设置。全部改用 copher 主题令牌 `--c-*`；网关日志事件走 `freetokens://log`。
- 独立 app：`free_tokens/desktop/src/pages/`，9 个页面：网关、密钥、模型、**Token账本**、签到、登录授权、**用量**、**日志**、设置；用 Tauri `invoke` / `listen("sidecar-log")` / 相对路径 `../api`。
- 两边调用同一套 admin API 形状（`/admin/pool`、`/admin/keys` 等），但 api 封装与页面已不一致；copher 侧缺 Token账本、用量、日志三页。

## 4. 实测证据（12-28 追加）

### 4.1 3456 端口归属

- `lsof -nP -iTCP:3456 -sTCP:LISTEN` → PID 34604，可执行文件为 `/Applications/Copher Freetokens.app/Contents/MacOS/freetokens`（17,671,650 B）。
- `lsof -p 34604` 显示它打开的数据库是 `~/Library/Application Support/com.copher.desktop/freetokens/freetokens.db`（+ `-wal`/`-shm`），日志为同目录 `freetokens.log`；cwd 为 `/`（相对 `db_path` 因此相对配置目录解析）。
- `curl http://127.0.0.1:3456/healthz` → `ok`。
- 结论：3456 上监听的就是 app 内嵌 sidecar，free_tokens 目录那套未在运行。

### 4.2 两个数据库的实际内容量

| 表 | app sidecar 库 | free_tokens 目录库 |
|---|---|---|
| api_keys | 1 | 1 |
| request_log | 40,247 | 229 |
| checkin_log | 828 | 10 |
| provider_creds | 2 | 2 |
| token_ledger | 0 | 0 |

两张库表结构相同，但 app sidecar 库里是 12-23 之后持续写入的活数据（4 万条请求），free_tokens 目录库停在 12-23 之前的历史快照，两者不会合并。

### 4.3 前端分叉量化（全文 diff 行数）

| 页面 | copher 行数 | free_tokens 行数 | + | - |
|---|---|---|---|---|
| Gateway | 132 | 134 | 58 | 56 |
| Keys | 205 | 178 | 85 | 110 |
| Models | 166 | 70 | 44 | 137 |
| Checkin | 193 | 99 | 29 | 119 |
| Login | 170 | 192 | 62 | 40 |
| Settings | 114 | 112 | 39 | 41 |
| api.ts | 207 | 46 | — | — |
| types.ts | 47 | 98 | — | — |

- 6 个同名页面全部被大幅改写，没有一个是原样同步的。
- 只存在于 free_tokens 的页面：`Ledger.tsx`（Token 账本）、`Logs.tsx`（日志）、`Usage.tsx`（用量）。
- 两边 api.ts / types.ts 也已分叉（copher 侧 api.ts 多出 ~160 行，含多实例/admin 地址逻辑）。

## 5. 未验证项 / 缺口

- 未逐行阅读 6 个页面 diff 的内容，只统计了行数；要判断某功能在 copher 侧是否等价，需逐文件比对。
- 未核对 `free_tokens/freetokens.db` 内请求记录的起止时间范围。
- 未实测 `prepare-sidecar` 重新编译后 sidecar 是否与当前 app 包内二进制完全一致（仅比对字节数与时间戳）。
- 本次未改动仓库内任何文件。
