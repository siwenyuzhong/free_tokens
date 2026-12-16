# 安全策略

## 支持的版本

仅对 `main` 分支的最新提交提供安全修复，不维护历史版本。

## 报告漏洞

请**不要**在公开 Issue 中披露漏洞细节或粘贴凭据、Cookie、PAT、`config.json`、`freetokens.db`。

- 使用 GitHub 的 [Private vulnerability reporting](https://github.com/siwenyuzhong/free_tokens/security/advisories/new)（仓库 Security 标签页 → Report a vulnerability）私密提交；
- 说明影响范围、复现步骤与受影响版本；涉及凭据的请先自行吊销或重置，只描述类型，不要贴出真实值。

## 安全设计

- 网关默认只监听 `127.0.0.1:3456`，不提供公网访问能力；
- `/admin/*` 管理接口需要 `admin_token`；留空时仅允许本机回环地址调用；
- 桌面版每次启动随机生成 admin token，只通过环境变量注入 sidecar；App 被强杀时 sidecar 在 2 秒内自退，不留孤儿进程；
- 上游票据（WorkBuddy refresh token、Qoder job token、Loomy / Tabbit 登录态等）只存放在本机 `freetokens.db`，不上传任何第三方；
- 本项目不含遥测、埋点或统计上报。

## 凭据与敏感文件

以下文件属于本机运行数据，已在 `.gitignore` 中忽略，**不要提交到仓库或分享给他人**：

| 文件 | 内容 |
| --- | --- |
| `config.json` | 上游 `api_key` / PAT、`admin_token` |
| `freetokens.db` | 已签发的 sk、上游票据、请求日志、签到记录、Token 账本 |
| `freetokens.log` | 运行日志（可能含请求信息） |
| `desktop/src-tauri/target`、`desktop/node_modules`、`bin/` | 构建产物与依赖 |

如不慎泄露：立即在对应平台吊销 / 重建 PAT 或 API key，重新执行 `./freetokens login -provider workbuddy` 刷新浏览器授权，并用 `./freetokens key revoke -id <id>` 吊销已发出的 sk。

## 使用边界

本项目面向个人自用，请遵守以下约定：

- 仅自用、仅使用自己的账号；
- 不分享自己的 sk，不批量注册账号；
- 不破解、不绕过验证码等风控；
- 不要把监听地址改成公网地址，不要暴露到公网；
- 遵守各上游服务的条款；因滥用、违反上游条款导致的账号限制、封禁或积分损失，由使用者自行承担。

## 许可与免责

代码采用 [PolyForm Noncommercial License 1.0.0](LICENSE)：允许个人非商业使用、修改与再分发，禁止商业用途；作者不提供商业支持或可用性保证。上述「使用边界」是对本项目的额外使用约定，与许可条款相互补充，也不代表作者对任何上游服务的授权。
