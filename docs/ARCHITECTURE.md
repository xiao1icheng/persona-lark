# 飞书协同（Persona Lark）工程架构说明

## 1. 设计理念

飞书协同（Persona Lark）是基于 **Persona Hub** 与 **飞书 / Lark 官方长连接** 打造的轻量级本地协作中枢与双 Bot 网关（为兼容存量配置与无缝升级，底层目录与扩展 ID 沿用 `persona-lark-studio` / `lark-studio`）：

- **不套壳降智**：直接编排本机 Persona Hub 与官方原生 CLI（`claude` / `codex` / `agy` / `codebuddy` / `lark-cli` / `agent-browser`），保持原汁原味的仓库感知、工作树隔离与内置工具能力。
- **飞书即入口，零公网暴露**：指挥 Bot 通过官方长连接接入，无需域名、公网 IP 或内网穿透；控制中枢仅监听 `127.0.0.1` 并要求随机 Session Token 与 Host 校验。
- **双 Bot 读写分轨**：指挥 Bot（写通道）与只读日报 Bot（读/推送通道）物理分轨，杜绝交互拍板与早晚报互相刷屏。
- **安全可分发**：零泄露打包门禁在构建期强制扫描敏感凭据与私有路径；所有配置原子写入并自动保留历史备份；升级与卸载绝不误删用户数据。

## 2. 平台支持策略

- **全平台原生支持（macOS / Linux / Windows · 纯 Go 零依赖）**：
  - **macOS（Apple Silicon / Intel）**：`launchd` 双服务托管 + macOS Keychain（`security -i` stdin 传密）+ `.app` / `.dmg` 安装包（内嵌预编译 `extensions/lark-studio`）。
  - **Linux（`amd64` / `arm64`）**：`systemd --user` 托管 + AES-256-GCM 0600 本地加密 + `.tar.gz` 发行包（内嵌侧边栏扩展）。
  - **Windows（`amd64` / `arm64`）**：Win32 JobObject 无黑窗进程树隔离 + `schtasks` 静默后台服务 + Windows DPAPI 密钥库 + 零依赖 WinForms 三页签中文 GUI 与 Inno Setup `.exe` 安装器（免管理员 UAC，零 Persona 可独立运行）。

## 3. 五层与三接口可插拔工程架构（v2.6.1）

```text
Layer 01 · 渠道接入层（internal/channel · ChannelAdapter / GuardedBot）
  ├─ 手机 / 桌面 Lark ──▶ 指挥 Bot（官方长连接，GuardedBot 写闸门 + Leader Epoch 代际围栏）
  └─ 只读日报 Bot ──────▶ 早晚报、周报、早间未读拍板卡、P0 告警（独立身份防串线）

Layer 02 · 常驻服务与调度层（Runtime Services · Leader/Standby 严格隔离）
  ├─ Studio Server     : 127.0.0.1 纯本地回环 REST API 与飞书监控服务（随机 Session Token + DeepClone）
  ├─ Bridge Engine     : Leader-Only 消费 + 并发任务池 + 会话串行锁 + --drain 停机闸门
  ├─ QuotaCoordinator  : 串行协调号池配额摘除、RoleBaseline 恢复与模型路由防抖
  ├─ Inbox & Radar     : 锁外 I/O + NFKC/去零宽红线归一化 + 2h 回看 + 老板雷达防误消警
  └─ Backup Guard      : PostgreSQL 逻辑快照（PGPASSWORD）+ .sha256 sidecar 缓存校验

Layer 03 · 执行器与知识层（internal/executor · Executor Registry）
  ├─ Persona SuperAgent: 多角色协作流水线 + 动态工作区 Fail-Closed 主脑护栏
  ├─ Standalone Runner : 独立原生 CLI 引擎（codex / claude / agy / codebuddy，只读 Fail-Closed）
  └─ Lark Knowledge    : 云端/本地统一角色授权的零依赖中英文 BM25 知识检索

Layer 04 · 状态与安全底座（internal/store · Repository + internal/fsatomic）
  ├─ fsatomic 统一底座 : 全仓唯一跨平台文件锁（flock / LockFileEx，禁符号链接）+ 唯一临时文件原子替换
  ├─ StateRepository   : 可插拔仓储接口（默认 json-wal：终态裁剪冷归档 + O(1) 尾行 WAL 哈希链自愈）
  ├─ Config Service    : config.Update 跨进程加锁增量更新 + Config.Clone() 深拷贝快照
  └─ Secret Vault      : macOS Keychain / Windows DPAPI / Linux AES-256-GCM + 非回环 ProbeHub 令牌隔离

Layer 05 · 扩展与分发层（Ops, Extension & Supply Chain）
  ├─ Persona Extension : API-First 侧边栏插件（优先调 Studio HTTP API，离线降级只读本地文件）
  ├─ Graceful Drain    : 收到 --drain / SIGHUP / SIGTERM 后停机闸门收敛再释放 Leader 租约
  └─ Zero-Leak Gate    : 构建期 273 文件零泄露硬门禁 + 全量 -race 回归与 SHA-256 发行校验
```

## 4. 关键安全边界

1. 控制中枢 API 拒绝任何非回环 Host（`127.0.0.1` / `localhost`）与跨站 Origin 请求。
2. 所有写配置操作先生成备份，再用 `tmp + fsync + rename`（0600 权限）原子替换。
3. 所有对外消息代发、高危命令、核心配置保存均需显式二次确认，绝不自动绕过。
4. 敏感凭据（Bot App Secret、外部平台 Token 等）进入 Secret Vault 后，前端接口仅返回 `configured: true/false` 与脱敏尾号，永不回显明文。
