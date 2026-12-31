# free_tokens 二进制包使用说明（含全部 11 种 provider 的登录方式）

## 1. 二进制是什么

`cmd/freetokens` 编译出的单文件即可执行程序，自带全部 provider 适配，**不需要 Node、不需要桌面 app**，只需要一份 `config.json` 和一个可写的目录（放 `freetokens.db`）。

```
freetokens serve      -config config.json      启动网关（默认 127.0.0.1:3456）
freetokens key add    -config c.json -name n [-daily-tokens 500000]
freetokens key list   -config config.json
freetokens key revoke -config c.json -id 1
freetokens models     -config config.json      列出所有可用模型别名
freetokens checkin    -config config.json [-provider qoder] [-force]
freetokens login      -config config.json -provider workbuddy
```

- 无参数 / 未知子命令会打印 usage 并退出 2。
- `serve` 另有一个 `-parent-pid N`：给桌面 sidecar 用，父进程消失就自杀；直接跑不要传。
- 配置文件里 `db_path` 写相对路径时，**以 config.json 所在目录为基准**解析（不是 CWD，代码见 `internal/config/config.go:Load`）。

最小 `config.json`：

```json
{
  "listen": "127.0.0.1:3456",
  "db_path": "freetokens.db",
  "admin_token": "自己设一个",
  "providers": [
    { "id": "workbuddy", "kind": "workbuddy", "endpoint": "https://www.workbuddy.cn", "platform": "workbuddy", "accounts": [{ "name": "me" }] }
  ]
}
```

`admin_token` 也可用环境变量 `FREETOKENS_ADMIN_TOKEN` 覆盖；留空则 `/admin/*` 只允许本机访问。

## 2. 关键分类：凭据从哪来

**只有 workbuddy 需要"登录"**（代码里唯一实现 `provider.Loginer` 接口的适配器）。
其余 10 种分两类：**读本机某个 app 的登录态/配置**（所以二进制包必须装在那台有对应 app 的机器上），或**直接给 token/api_key**。

| kind | 凭据来源 | 二进制包能否独立用 | 怎么配 / 怎么登录 |
|---|---|---|---|
| **workbuddy** | 浏览器扫码登录后写进 `freetokens.db` 的 `provider_creds` 表，带 refresh token 自动续期 | ✅ 独立可用 | `freetokens login -config config.json -provider workbuddy`，或网关起来后调 `POST /admin/login` |
| **qoder** | `accounts[].api_key` = qoder.com / qoder.cn → account/integrations 里的 Personal Access Token | ✅ 独立可用 | 直接填 `api_key`，无需登录命令 |
| **openaiapp** | 通用 OpenAI 兼容上游（OpenRouter :free / Groq / GLM 等），用 `api_key` 或 `token` | ✅ 独立可用 | 填 `base_url` + `api_key`/`token` |
| **anthropic** | Anthropic Messages 兼容上游，用 `api_key` | ✅ 独立可用 | 填 `base_url` + `api_key` |
| **loomy** | 读 iFlytek Loomy 桌面 app 的 `auth-session.json`（每次调用现读，app 里重登自动生效） | ❌ 需要本机装有 Loomy | `session_file` 可覆盖默认路径 |
| **minimax** | 读 MiniMax Code app 的 `~/.minimax/auth/prod/cn/mcode-public/auth.json` | ❌ 需要本机装有 MiniMax Code 并登录 | `session_file` 可覆盖 |
| **cherry** | 读 Cherry Studio 的 `cherrystudio.sqlite` 里 Unified API Gateway 的 host/port/key | ❌ 需要本机装有 Cherry Studio 并开启网关 | `db_path` 可覆盖；`accounts` 写 `local` |
| **tabbit** | 读 Tabbit Browser 的 Chromium `Cookies` 库 + macOS Keychain 里的 AES key（或用 `accounts[].token` 直接给 JWT） | ❌ 需要本机装有 Tabbit Browser 并登录 | `cookie_db` / `safe_storage_key` 可覆盖；`room_id` 可选 |
| **scnet** | 读 SCNet 计算服务 app 的 `config.json` 里加密的 `desktopActiveSession`，Go 侧解密成 Bearer API key | ❌ 需要本机装有计算服务并登录 | `session_file` 可覆盖 |
| **opencode** | 走本机 `opencode serve` 的 `service.json` 会话（官方客户端拒绝第三方 HTTP，必须借官方进程） | ❌ 需要本机跑 opencode 服务 | `service_dir` / `directory` 可覆盖 |
| **deveco** | 走本机 DevEco Code 的本地 session API（华为 fork 的 opencode） | ❌ 需要本机跑 DevEco 服务 | `endpoint`、`password`、`service_dir` 可覆盖 |

> 判断标准：**kind 名字是 app 名的，都要本机有那个 app 的登录态；`workbuddy` 是唯一把登录票据存进 freetokens 自己数据库的**，所以打成二进制包拷到另一台机器仍然能用。

## 3. workbuddy 登录的完整流程

**方式 A：命令行（推荐）**

```bash
./freetokens login -config config.json -provider workbuddy
```

1. 程序 POST `/v2/plugin/auth/state?platform=workbuddy` 拿 `state` + `authUrl`；
2. 把链接打印到终端（`打开下面的链接完成 workbuddy/me 登录（5 分钟内有效）:`），用浏览器打开、扫码/授权；
3. 程序每 2 秒轮询 `/v2/plugin/auth/token?state=...`，拿到 `accessToken/refreshToken/uid` 后写入 `freetokens.db` 的 `provider_creds` 表；
4. 打印 `登录成功: workbuddy/me（票据已持久化，之后自动续期）`；
5. 之后 access token 过期会用 `X-Refresh-Token` 自动刷新；刷新被拒才需要重新登录。

超时 5 分钟（`context.WithTimeout(..., 5*time.Minute)`），超时需重跑。

**方式 B：HTTP 接口（网关已在跑时）**

```bash
# 发起登录（返回 202 started）
curl -X POST http://127.0.0.1:3456/admin/login \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"provider":"workbuddy"}'

# 轮询状态，直到 state 变 success/error/expired，期间 auth_url 字段就是给浏览器开的链接
curl "http://127.0.0.1:3456/admin/login/status?provider=workbuddy" \
  -H "Authorization: Bearer $ADMIN_TOKEN"

# 取消
curl -X POST http://127.0.0.1:3456/admin/login/cancel \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"provider":"workbuddy"}'
```

状态机：`idle` → `pending`（带 `auth_url`）→ `success` / `error` / `expired`。同一 provider 已有 pending 任务时再 POST 会返回 409。

**为什么命令行方式不依赖网关**：`runLogin` 直接 `makeProvider` 构造适配器，不走 pool，所以 workbuddy 还没登录、模型发现失败时也能登录（注释见 `cmd/freetokens/main.go:124-126`、`308-310`）。

## 4. 二进制包部署步骤（以 workbuddy 为例）

```bash
# 1. 放好二进制和配置
mkdir -p ~/freetokens && cd ~/freetokens
cp /path/to/freetokens .
cat > config.json <<'EOF'
{ "listen":"127.0.0.1:3456", "db_path":"freetokens.db", "admin_token":"改成你的",
  "providers":[{"id":"workbuddy","kind":"workbuddy","endpoint":"https://www.workbuddy.cn","platform":"workbuddy","accounts":[{"name":"me"}]}] }
EOF

# 2. 先登录（此时还没有 db 里的票据，但 login 不依赖 pool）
./freetokens login -config config.json -provider workbuddy

# 3. 起网关
./freetokens serve -config config.json

# 4. 造一个访问密钥给客户端用
./freetokens key add -config config.json -name me -daily-tokens 500000
./freetokens models -config config.json

# 5. 客户端填 http://127.0.0.1:3456/v1 + 上一步的 key
```

需要后台常驻就用 systemd / launchd 托管 `serve`，**不要**传 `-parent-pid`。

## 5. 登录态失效怎么判断和恢复

- 日志里出现 `refresh token rejected; run 'freetokens login -provider workbuddy' again` → 重跑第 2 步即可。
- 账号被平台停用（431 + Account Suspension）会被单独分类为 `ErrAccountSuspended`，重登没用，冷却 24h。
- 读本机 app 登录态的 6 种（loomy/minimax/cherry/tabbit/scnet/opencode/deveco）：**在对应 app 里重新登录即可，freetokens 不用改配置也不用重启**（都是每次调用现读）。这是它们和 workbuddy 最大的区别。
- `checkin` 子命令可单独跑每日签到：`./freetokens checkin -config config.json -provider qoder -force`；`auto_checkin: false` 可关掉 serve 里的定时签到。

## 6. 未验证 / 缺口

- 上述子命令输出来自实跑 `./freetokens-scnet -h`（12-24 09:14 构建）；`serve`/`login` 的实际交互流程按源码阅读得出，未实跑登录（会打开真实浏览器、需要真实账号）。
- 各 provider 的默认路径（loomy/minimax/cherry/tabbit/scnet/opencode/deveco）来自各自 `default*Path()` 函数注释，未逐台机器验证文件是否存在。
