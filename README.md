# Persona Lark Studio

> 把基于 Persona SuperAgent 的多模型 AI 团队装进飞书 / Lark —— 面向 macOS 与 Linux 的轻量级一键部署中枢与双 Bot 协作网关。

## 核心特性

- **6 步可视化部署向导**：支持全新部署与安全接管已有 Persona 环境，原地升级与卸载保留数据。
- **双 Bot 读写分轨（免公网）**：指挥 Bot 走官方长连接接任务与 Card 2.0 交互，只读日报 Bot 专责早晚报、周报、未读分拣拍板卡与紧急告警。
- **早间未读实证分拣**：扫描群聊/私聊/云文档，调用 Persona 核验真实落地态、剔除已结案旧账，浓缩为 Card 2.0 拍板清单，确认后再代发对接。
- **Lark 云文档知识库自由编排**：直接复用已登录的 `lark-cli` 枚举 Wiki 空间 / Docx / Drive Folder，按角色（`main` / `worker` / `digest` / `observer`）细粒度授权。
- **9 角色模型路由与配额容灾**：集中管理 `auto / agy / codex` 路由策略与免费替补回落，修改前二次确认、原子写入并自动备份。
- **6-CLI 统一跟随与平滑重载**：纳管 `agy`、`codex`、`claude`、`codebuddy`、`lark-cli`、`agent-browser`，忙时跳过不强杀；配置更新走 `--drain` 等待在途任务收尾。
- **零明文安全与零泄露门禁**：macOS Keychain / Linux AES-256-GCM 凭据保护、127.0.0.1 随机令牌防越权、构建期零泄露扫描阻断隐私混入。
- **Persona 官方侧边栏扩展**：配套 `extensions/lark-studio`，直接嵌入 Persona App / Web 侧边栏并向主脑提供已授权知识库 MCP 只读工具。

## 快速开始

```bash
# 编译单二进制
go build -o dist/persona-lark-studio ./cmd/persona-lark-studio

# 启动可视化控制中枢（自动打开浏览器，仅监听 127.0.0.1）
./dist/persona-lark-studio studio

# 运行 7 项端到端健康体检
./dist/persona-lark-studio doctor

# 运行双 Bot 桥接引擎
./dist/persona-lark-studio bridge

# 执行零泄露打包门禁检查
./dist/persona-lark-studio leak-check
```

## 打包发行

```bash
# macOS (.app + .dmg + SHA256SUMS)
./packaging/build-macos.sh

# Linux (amd64 / arm64 .tar.gz + SHA256SUMS)
./packaging/build-linux.sh
```

## 平台路线图

- **v1.0**：macOS（arm64 / amd64）与 Linux（amd64 / arm64）原生完整支持。
- **v1.1（规划）**：Windows 10/11 WSL2 自动引导模式。
