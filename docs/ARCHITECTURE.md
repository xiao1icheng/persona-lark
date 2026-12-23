# 飞书协同（Persona Lark）工程架构说明

## 1. 设计理念

飞书协同（Persona Lark）是基于 **Persona Hub** 与 **飞书 / Lark 官方长连接** 打造的轻量级本地协作中枢与双 Bot 网关（为兼容存量配置与无缝升级，底层目录与扩展 ID 沿用 `persona-lark-studio` / `lark-studio`）：

- **不套壳降智**：直接编排本机 Persona Hub 与官方原生 CLI（`claude` / `codex` / `agy` / `codebuddy` / `lark-cli` / `agent-browser`），保持原汁原味的仓库感知、工作树隔离与内置工具能力。
- **飞书即入口，零公网暴露**：指挥 Bot 通过官方长连接接入，无需域名、公网 IP 或内网穿透；控制中枢仅监听 `127.0.0.1` 并要求随机 Session Token 与 Host 校验。
- **双 Bot 读写分轨**：指挥 Bot（写通道）与只读日报 Bot（读/推送通道）物理分轨，杜绝交互拍板与早晚报互相刷屏。
- **安全可分发**：零泄露打包门禁在构建期强制扫描敏感凭据与私有路径；所有配置原子写入并自动保留历史备份；升级与卸载绝不误删用户数据。

## 2. 平台支持策略

- **Phase 1（当前交付）**：macOS（Apple Silicon / Intel）原生支持（`launchd` 托管 + macOS Keychain 凭据加密 + `.app` / `.dmg` 安装包）与 Linux（`amd64` / `arm64`，`systemd --user` 托管 + AES-256-GCM 0600 本地加密 + `.tar.gz` 发行包）。
- **Phase 2（规划）**：Windows 10/11 通过 **WSL2 自动引导模式** 在 WSL2 内运行 Persona Hub 与桥接服务，桌面控制台通过本机回环直连。

## 3. 五层工程架构

```text
Layer 01 · 接入层（Access）
  ├─ 手机 / 桌面 Lark ──▶ 指挥 Bot（官方长连接，白名单鉴权，Card 2.0 交互）
  └─ 只读日报 Bot ──────▶ 早晚报、周报、早间未读拍板卡、P0 告警（独立身份防串线）

Layer 02 · 常驻服务与调度层（Runtime Services）
  ├─ Studio Server     : 127.0.0.1 纯本地回环 REST API 与飞书监控服务（随机 Session Token，供 Persona 扩展与 Bridge 调用）
  ├─ Bridge Engine     : Command Bot 长连接消费 + 并发任务池 + 会话串行锁 + --drain 排空
  ├─ Triage Observer   : 未读消息/文档聚合 + Persona 实证核验 + 剔除已结案 + 拍板推送
  ├─ CLI Updater       : 6-CLI 版本体检 + 进程忙时跳过（deferred_busy）
  └─ Backup Guard      : PostgreSQL 逻辑快照轮转 + SHA-256 校验

Layer 03 · 多模型与知识层（Intelligence & Knowledge）
  ├─ Persona SuperAgent: 多角色协作流水线 + 异构对抗审查 + 独立 worktree
  ├─ Model Router      : 9 角色模型路由矩阵（auto / agy / codex + 免费替补回落）
  └─ Lark Knowledge    : 复用 lark-cli 枚举 Wiki / Docx / Folder / Base，按角色授权

Layer 04 · 状态与安全层（State & Security）
  ├─ Persona PostgreSQL: Hub 权威真源（定时逻辑备份）
  ├─ Bridge WAL Store  : 原子写入 + 去重 + 断点续办
  ├─ Secret Vault      : macOS Keychain / Linux AES-256-GCM（绝不明文落盘、绝不回显）
  └─ Loopback & ACL    : 127.0.0.1 + 256-bit 随机令牌 + Host/Origin 校验

Layer 05 · 自愈、扩展与分发层（Ops, Extension & Supply Chain）
  ├─ Persona Extension : 官方规范侧边栏插件（nav_page + overview_card + MCP 只读工具）
  ├─ Graceful Drain    : 收到 --drain / SIGHUP / SIGTERM 后等待在途任务收尾再退出
  └─ Zero-Leak Gate    : 构建期敏感信息硬门禁 + SHA-256 发行校验
```

## 4. 关键安全边界

1. 控制中枢 API 拒绝任何非回环 Host（`127.0.0.1` / `localhost`）与跨站 Origin 请求。
2. 所有写配置操作先生成备份，再用 `tmp + fsync + rename`（0600 权限）原子替换。
3. 所有对外消息代发、高危命令、核心配置保存均需显式二次确认，绝不自动绕过。
4. 敏感凭据（Bot App Secret、外部平台 Token 等）进入 Secret Vault 后，前端接口仅返回 `configured: true/false` 与脱敏尾号，永不回显明文。
