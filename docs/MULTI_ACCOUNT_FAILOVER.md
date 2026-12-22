# 四模型多账号自动切号指南（Codex / Claude / Gemini / GLM）

Persona Lark Studio 内置统一四模型多账号号池（`account-pool`），覆盖 **收件拟稿（Inbox）**、**独立轻量执行器（Standalone）**、**跨模型交叉二审（Second Review）**，并在 **飞书桥接（Bridge）** 侧与 Persona Hub 原生多 launcher 联动：遇到配额耗尽、鉴权失败或上游不可用时，**优先切同模型备用账号**，同模型全部冷却/耗尽后再跨模型降级。

---

## 1. 四大模型隔离方式与自动发现规则

| 模型 | 底层隔离方式 | 自动发现位置 | 也支持手工配置 |
|---|---|---|---|
| **Codex** | `CODEX_HOME=<dir>` | `~/.codex`、`~/.codex-*` | 任意目录 + 可选 Persona Launcher |
| **Claude** | `CLAUDE_CONFIG_DIR=<dir>`（含 Keychain 隔离） / `--settings` / `ANTHROPIC_API_KEY` | `~/.claude`、`~/.claude-*`、`~/.persona-lark-studio/accounts/claude/*` | 目录 / settings.json / 加密保险箱 API Key / Launcher |
| **Gemini (AGY)** | 独立 `HOME=<dir>`（原生互通 Persona `agy-profiles`） | `~/.gemini`（主号）、`~/.persona/agy-profiles/*/home`（自动过滤未登录槽位）、`~/.agy-accounts/*`、`~/.agy-*`、`~/.persona-lark-studio/accounts/gemini/*` | 独立 HOME 目录 + Persona Launcher（`agy@<id>`） |
| **智谱 GLM** | `claude --settings <json> --setting-sources ""`（按密钥指纹去重） | `~/.persona/launcher-settings/glm*.json`、`~/.persona-lark-studio/accounts/glm/*.json` | settings.json / 加密保险箱 API Key（瞬时 0600 文件用后即删） / Launcher |

---

## 2. 如何添加与登录各模型备用账号

### 推荐方式：可视化一键加号（无需敲终端命令）
- **Persona App 侧边栏 →「多模型账号池」**（通过 `extensions/lark-studio` 扩展提供）或 **Studio 控制台（`http://127.0.0.1:18770`）→ 运维加固页**：
  - **Gemini (AGY) / Codex / Claude 订阅号**：选择平台、填可选备注名（留空自动编号 `backup2`、`backup3`…），点「一键添加并登录」，后台自动建隔离目录并拉起浏览器完成 OAuth 授权（同步展示官方 `https://` 兜底链接，支持随时取消）。
  - **智谱 GLM / Claude API Key**：选对应 Key 模式并粘贴密钥，直接密文写入本地加密保险箱立即生效。

### 命令行备用方式

### Codex 备号
```bash
CODEX_HOME="$HOME/.codex-second" codex login
```
登录完成后 Studio 自动发现（无需额外配置）。

### Claude 备号
- **OAuth 账号目录**（推荐，macOS Keychain 按目录隔离）：
  ```bash
  mkdir -p "$HOME/.claude-second"
  CLAUDE_CONFIG_DIR="$HOME/.claude-second" claude auth login
  ```
- **API Key 备号**（密文存保险箱，不落明文）：
  ```bash
  export CLAUDE_KEY_2="<your-key>"
  persona-lark-studio account-pool --provider claude --add --id claude-api2 --label "Claude API 备号" --api-key-env CLAUDE_KEY_2
  unset CLAUDE_KEY_2
  ```

### Gemini / AGY 备号
- **推荐（一次登录，Persona + Studio 双端互通）**：通过 Persona 原生多号池添加并登录，Studio 自动发现已登录的 `~/.persona/agy-profiles/<id>/home` 并自动绑定 `agy@<id>`：
  ```bash
  ~/.persona/bin/personad node agy-profile add backup1 --name "Gemini 备号 1"
  ~/.persona/bin/personad node agy-profile login backup1
  ```
- **独立目录方式**（仅给 Studio 独立执行器使用）：
  ```bash
  mkdir -p "$HOME/.agy-accounts/backup2"
  HOME="$HOME/.agy-accounts/backup2" agy login
  ```

### 智谱 GLM 备号
- **通过加密保险箱添加**（推荐，运行时仅生成瞬时 `0600` 文件、执行完立即销毁）：
  ```bash
  export GLM_KEY_2="<your-zhipu-key>"
  persona-lark-studio account-pool --provider glm --add --id glm-2 --label "GLM 备号2" --api-key-env GLM_KEY_2 --model glm-5.4
  unset GLM_KEY_2
  ```
- 或在 Studio Web 控制台 → 运维加固页「四模型多账号自动切号池」展开表单直接填写。

---

## 3. 调度策略与分错冷却机制

- **两种调度策略**（可按模型或全局切换）：
  - `priority`（默认）：按优先级 `主号 → 备号1 → 备号2` 顺序使用，主号冷却才切备号。
  - `round_robin`：按最近使用时间（LRU）轮询均摊多账号用量。
- **分错递进冷却**：
  - `quota`（429 / 额度用完 / `Individual quota reached` / 智谱 `1113/1302/1303/1305`）：30m → 60m → 120m
  - `auth`（401 / 403 / 未登录 / 智谱 `1001-1004`）：60m → 120m
  - `unavailable`（502 / 503 / 504 / 529 / `overloaded` / 超时）：5m → 15m → 30m
  - `temporary`（其他瞬时错误）：1m → 5m → 15m → 30m
- **常用 CLI 命令**：
  ```bash
  persona-lark-studio account-pool                              # 查看四模型号池总览
  persona-lark-studio account-pool --provider glm               # 只看 GLM 号池
  persona-lark-studio account-pool --strategy round_robin       # 全局切为轮询均摊
  persona-lark-studio account-pool --provider all --reset all   # 一键解除全部冷却
  ```

---

## 4. Persona 本体主对话同族切号联动

飞书桥接（`bridge`）在通过 Persona Hub 执行任务时，若收到可恢复的配额/限流报错或命中熔断守卫：
1. 优先查询已配置的同族 `launcher` 绑定与 Persona Hub `GET /api/v1/launchers`、`GET /api/v1/machines/{id}/agy-profiles`（自动跳过未登录/已禁用槽位）与 `GET /api/v1/usage/windows`；
2. 若同模型家族存在其他健康且未满额的 launcher（例如 `agy` → `agy@backup1`、`codex` → `codex-2`、`claude` → `claude-2`、`glm` → `glm-2`），**优先切到同族备号**；
3. 同族所有账号都已尝试失败或耗尽时，再自动跨模型切换并可热降级至 `standalone` 四模型多账号执行器。
