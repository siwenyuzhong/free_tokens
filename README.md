<p align="center">
  <img src=".github/assets/logo.png" width="110" alt="FreeTokens">
</p>
<p align="center">用 Go + Tauri/React 开发的个人免费额度中转网关。</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white" />
  <img alt="Tauri" src="https://img.shields.io/badge/Tauri-2-FFC131?style=flat-square&logo=tauri&logoColor=black" />
  <img alt="React" src="https://img.shields.io/badge/React-19-61DAFB?style=flat-square&logo=react&logoColor=black" />
  <img alt="SQLite" src="https://img.shields.io/badge/SQLite-embedded-003B57?style=flat-square&logo=sqlite&logoColor=white" />
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-PolyForm%20Noncommercial%201.0.0-orange?style=flat-square" /></a>
</p>

<p align="center">
  <img src=".github/assets/index.png" alt="FreeTokens 桌面端模型页" width="900" />
</p>

FreeTokens 是一套面向个人的免费额度中转站：起一个本地网关，发一个 `sk-ft-xxx`，让 OpenCode、Cursor、Claude Code 等 AI 编码客户端通过它消费 WorkBuddy、Qoder、OpenCode、MiniMax、Loomy、Tabbit 等上游的免费模型与签到积分。后端是单个 Go 二进制，所有账号票据、sk、请求日志、签到记录和 Token 账本都落在本机 SQLite；另带一个 Tauri + React 桌面壳，把网关、密钥、模型、签到、日志全部搬进图形界面。

> 边界约定：仅自用、仅自己的账号、不分享 sk、不批量注册、不破解验证码；服务默认只监听 `127.0.0.1`，不要暴露公网。安全策略与漏洞报告见 [SECURITY.md](SECURITY.md)。

---

### 安装

从源码构建（需要 Go 1.26+；桌面端另需 Node 18+ / pnpm 与 Rust）：

```bash
# 后端：单文件二进制
CGO_ENABLED=0 go build -o freetokens ./cmd/freetokens

# 桌面端：开发运行 / 出包
cd desktop
pnpm install
pnpm tauri dev            # 开发运行
pnpm tauri build          # 出包：src-tauri/target/release/bundle/macos/FreeTokens.app
```

也可以直接用仓库里已经构建好的本机二进制 `./freetokens` 或 `./freetokens.exe`。

### 快速开始

```bash
# 1. 复制配置模板，填入真实凭据（见下）
cp config.example.json config.json

# 2. 启动网关（后台每 30 分钟自动签到领积分）
./freetokens serve -config config.json &

# 3. 生成自己的 sk（客户端用它接入）
./freetokens key add -config config.json -name me

# 4. WorkBuddy 浏览器授权（仅首次，登录一次长期有效）
./freetokens login -config config.json -provider workbuddy

# 5. 重启 serve（登录前模型发现失败会跳过该 provider）
pkill -f "freetokens serve" && ./freetokens serve -config config.json &

# 6. 手动触发一轮签到，验证票据与领取结果
./freetokens checkin -config config.json
```

各 provider 首次"建立登录态"要做什么：

| provider | 需要配置什么 | 首次额外动作 | 有效期 |
|---|---|---|---|
| qoder | `accounts[].api_key` = PAT（`pt_` 开头） | 无，全自动换票 | 24h 票 + 自动续期 |
| workbuddy | 无密钥；accounts 只要 `name` | 跑一次 `freetokens login` 浏览器扫码 | 30 天票 + 自动续期 |
| openaiapp | `base_url` + `api_key`；签到需自备 `checkin_url` | 无 | 凭 key 长期 |
| opencode | `kind=opencode`（桥接本地 OpenCode 登录态）或 `openaiapp` + key | 本机 OpenCode 登录一次 | 跟随本地登录态 |
| deveco | `kind=deveco`（桥接本地 deveco serve 会话） | 本机 deveco serve 运行并登录 | 跟随本地会话 |
| minimax | `kind=minimax`（复用 `anthropic` 协议 + 本地登录态） | 本机 MiniMax Code 登录一次 | 跟随本地登录态 |
| loomy | 无密钥；accounts 只要 `name` | 本机 Loomy 客户端登录一次 | 跟随 Loomy 登录态，自动读取 |
| tabbit | 无密钥；accounts 只要 `name` | 本机 Tabbit 浏览器登录一次 | 读取本地 Cookie，自动续期 |
| cherry | 无密钥；accounts 只要 `name` | 在 Cherry Studio 里开启「API Gateway」并保持应用运行 | 读取本地设置，跟随网关运行状态 |
| anthropic | `base_url` + `api_key` | 无 | 凭 key 长期 |

`config.json` 结构（完整示例见 `config.example.json`）：

```json
{
  "listen": "127.0.0.1:3456",          // 监听地址，只绑定本机
  "db_path": "freetokens.db",          // SQLite 路径：sk、票据、日志、账本
  "admin_token": "change-me-admin",    // /admin/* 管理令牌，空 = 仅允许本机
  "providers": [
    {
      "id": "qoder",
      "kind": "qoder",                 // openaiapp | anthropic | qoder | workbuddy | opencode | deveco | minimax | loomy | cherry | tabbit
      "site": "qoder",                 // qoder | qoder-cn
      "accounts": [{ "name": "me", "api_key": "pt_xxx" }],
      "model_map": {}                  // 留空 {} = 启动时自动发现
    }
  ],
  "groups": { "cheap": ["workbuddy", "openrouter"] }   // 模型分组，组名可作为 model 使用
}
```

### 功能模块

| 分组 | 模块 |
| --- | --- |
| 协议入口 | OpenAI 兼容 `/v1/chat/completions` · Anthropic `/v1/messages`（双面翻译） · `/v1/models` · `/healthz` |
| 上游 Provider | Qoder · WorkBuddy · OpenCode · DevEco · MiniMax · Loomy · Cherry Studio · Tabbit · OpenRouter / OpenAI 兼容 · 通用 Anthropic |
| 账号池路由 | 会话粘性（30 分钟） · 声明顺序路由 · 失败自动 failover · 冷却惩罚 · 模型分组 `groups` |
| 密钥与配额 | sk 签发 / 列表 / 吊销 · 每日 token 预算 · 管理接口 `/admin/*` |
| 签到 | 后台 30 分钟轮询（每账号每日一次） · CLI 手动 / `-force` 强制 · 签到历史 |
| Token 账本 | 记录各厂商 base_url / model_id / sk（`token_ledger` 表），仅作备忘台账，不参与路由 |
| 桌面端 | 网关 · 密钥 · 模型 · Token账本 · 签到 · 登录授权 · 用量 · 日志 · 设置 · 轻量模式（仅菜单栏） |

### 能做什么

- **双协议网关**：同时接收 OpenAI 与 Anthropic 协议请求，`/v1/messages` 自动双向翻译，Claude Code 可直接接入
- **多上游复用**：读取本机应用的登录态（WorkBuddy、Qoder PAT、OpenCode、DevEco、MiniMax、Loomy、Cherry Studio、Tabbit），不填密钥也能用
- **智能路由**：同一对话 30 分钟内固定同一账号吃上游 prompt 缓存；按声明顺序服务、失败自动 failover；流式请求只在首字节前可 failover
- **冷却惩罚**：配额耗尽 6h、凭据失效 72h、账号停用 24h、一般故障 3min；`/admin/pool` 可看每个账号的冷却状态
- **自动签到**：后台每 30 分钟轮询一次，每账号每天只签一次；遇到验证码类签到不破解，报错后手动在官方页面完成
- **自己的 sk**：`sk-ft-xxx` 鉴权，可设置每日 token 预算，随时吊销；请求日志与用量按天统计
- **桌面版**：Tauri 壳内嵌同一个 Go 二进制作为 sidecar，网关状态灯、实时日志、密钥管理、模型列表、签到、用量图表一屏搞定；admin token 每次启动随机生成，强杀 App 时 sidecar 2 秒内自退
- **轻量模式**：隐藏窗口与 Dock 图标，只保留顶部菜单栏小图标，点击即可启停网关、签到或退出

### 客户端接入

**OpenAI 协议**（opencode / Cursor / 脚本）：

```bash
export OPENAI_BASE_URL=http://127.0.0.1:3456/v1
export OPENAI_API_KEY=sk-ft-xxxx
```

**Claude Code**（Anthropic 协议，走 `/v1/messages`）：

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:3456
export ANTHROPIC_AUTH_TOKEN=sk-ft-xxxx
export ANTHROPIC_MODEL=<模型名>
```

`model` 用 `model_map` 的别名（如 `wb/deepseek`、`free/qwen3-coder`、`tabbit/default`）或自动发现的真实 key；`model_map` 留空 `{}` 即启动时自动发现。

```bash
curl -s http://127.0.0.1:3456/v1/chat/completions \
  -H "Authorization: Bearer sk-ft-xxxx" -H "Content-Type: application/json" \
  -d '{"model":"<模型名>","messages":[{"role":"user","content":"你好"}],"stream":true}'
```

### 日常运维

```bash
./freetokens key list -config config.json                 # 各 sk 今日用量
./freetokens key revoke -config config.json -id 1         # 吊销
./freetokens models -config config.json                   # 列出当前配置下全部可用模型名
./freetokens login -config config.json -provider workbuddy        # WorkBuddy 浏览器授权（一次）
./freetokens checkin -config config.json                   # 手动签到全部 provider
./freetokens checkin -config config.json -provider qoder -force   # 只签 Qoder，今日已签也重新查询
curl -H "Authorization: Bearer <admin_token>" \
  http://127.0.0.1:3456/admin/pool                        # 账号冷却状态
```

签到记录存在 `freetokens.db` 的 `checkin_log` 表，可 `sqlite3 freetokens.db "SELECT * FROM checkin_log ORDER BY id DESC LIMIT 10"` 查看。

### 桌面版（Tauri）

桌面版覆盖 CLI 的全部功能，引擎就是同一个 Go 二进制，以 sidecar 子进程形式由 App 拉起：

- **数据目录**：`~/Library/Application Support/dev.freetokens.desktop/`（独立于项目目录的 `config.json` / `freetokens.db`）。
- **导入已有配置**：设置页 →「从现有 config.json 导入」，选择项目里的 `config.json`，会连同同目录的 `freetokens.db`（sk、票据、签到史）一起拷入。导入前先停掉 CLI serve，避免数据库边写边拷。
- **与 CLI 共存**：同一时刻只有一个进程能占 `127.0.0.1:3456`。用桌面版就不要再 `./freetokens serve`，否则前端会报「端口被占用 / 网关未运行」。
- **页面**：网关（状态灯、重启 / 停止、账号冷却表、sidecar 实时日志）、密钥、模型、Token账本、签到、登录（WorkBuddy 浏览器授权，轮询状态、可取消）、用量（14 天柱状 + 每 sk 今日用量）、日志、设置。

### 代码结构

```
cmd/freetokens        CLI（serve / key / models / checkin / login）
internal/config       config.json 结构与 provider 转换
internal/gateway      HTTP 入口：sk 鉴权、预算、/v1/chat/completions、/v1/messages(Anthropic 双面翻译)、桌面控制面
internal/provider     各上游适配：openaiapp、anthropic、qoder、workbuddy、opencode、deveco、minimax、loomy、cherry、tabbit
internal/router       账号池：顺序路由、冷却、会话粘滞、模型分组
internal/store        SQLite：api key、请求日志、签到日志、票据、Token账本
internal/checkin      30 分钟签到轮询（每天每账号一次）
desktop/              Tauri 2 + React 19 桌面壳（侧边菜单 9 页 + 轻量模式）
```

### 文档

- [使用说明.md](使用说明.md)：完整的配置、各 provider 登录方式与日常运维手册

### 许可

本项目采用 [PolyForm Noncommercial License 1.0.0](LICENSE)：允许个人非商业使用、修改与再分发，**禁止商业用途**；使用时请遵守各上游服务的条款。安全策略与使用边界见 [SECURITY.md](SECURITY.md)。
