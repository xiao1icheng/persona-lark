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

- **v1.6（当前内测）**：新增 **飞书多模态附件下载与合并转发自动展开**（截图/文件/富文本内嵌图/合并转发直通 Persona 与草稿预览）、**群聊 `@我` 拟稿确认开关**、**按联系人分语气预设与一键静音名单**、**手机端 `/cwd` `/new` `/history` 会话控制指令**、**控制台 SSE 实时推送流 + 在线脱敏日志查看器 + Outbox 手动重发/丢弃按钮**，并同步升级 **Persona 侧边栏扩展**（草稿/Outbox 指标与 `larkstudio_local_kb_search` 只读 MCP 工具）。
- **v1.5**：新增 **持久化可靠 Outbox 断线重试队列（幂等键 + 指数退避，重启不丢终态卡片）**、**Card 2.0 `DeltaCoalescer` 真流式合并刷卡**、**P2P 私聊断线有界尾扫补采（`CatchupLoop`）**、**群聊 `@机器人` 灰度开关与白名单**、**macOS/Linux 自动探测 nvm/Homebrew `lark-cli` 路径**，以及 **Studio 控制台 UI 全面升级**（炭黑/浅色主题切换、实时配额进度条、磁盘水位、本地知识检索面板、S/M/L Diff 风险分层面板、保守磁盘 GC 面板与任务/Outbox 监控）。
- **v1.4**：P0/P1 真加急 DING 降级链（`phone → sms → app`）、Card 2.0 28 KB 安全限额、零 LLM 成本 S/M/L Diff 风险分层、保守磁盘 GC、零依赖中文双字 + 英文标识符本地 Markdown 检索，以及 `nice(+10)` / 独立进程组防卡顿。
- **v1.3**：macOS（Apple Silicon / Intel）与 Linux（amd64 / arm64）原生完整支持；Card 2.0 卡片内联改稿直发、一键精简/换档重拟、30 分钟稍后提醒、一键转 `@fast` 只读查证回填、一键建飞书/本机双轨待办与手机 Lark 快捷指令。
- **v1.7（规划）**：Windows 10/11 WSL2 自动引导模式与免 Persona 独立 API Key 轻量模式。

## 个人私聊智能卡片与本地风格自学习（v1.1 → v1.3）

运行 Studio 时设置 `STUDIO_INBOX_PROFILE` 为已登录的个人 Lark CLI profile（默认不开启，与 bridge 任务通道分离）。需要个人私聊搜索、读取、回复权限；机器人仅用于向本人发确认卡，并启用长连接回调 `card.action.trigger`（回调不可用时也可在本机 Studio 首页直接点确认/忽略）。

```sh
STUDIO_INBOX_PROFILE='<profile>' \
STUDIO_INBOX_DRAFTER=auto \
STUDIO_INBOX_SIMPLE=1 \
STUDIO_INBOX_DEBOUNCE_SEC=12 \
./dist/persona-lark-studio studio
```

- **连发防抖合并（`STUDIO_INBOX_DEBOUNCE_SEC=12`，v1.2 新增）**：同一私聊对方连续发多条消息时等待静默窗口后再合并拟稿（有待定消息时自动缩短轮询间隔，最长等待上限 45 秒防饿死），显著减少“新消息已到导致草稿作废”，并将连发正文合并展示在确认卡片预览中；若静默期内本人已回复则直接取消拟稿。
- **本地脱敏风格自学习（v1.2 新增）**：持续统计直接发送、本人手动回复、忽略、作废与防抖省调用次数，并在本人直接回复后对比「AI 原稿 vs 本人真实回复」，经 11 类隐私/凭证/线上变更/Prompt 注入过滤后写入本机 `~/.persona-lark-studio/style_memory.json`（权限 0600，最多 40 条环形样本、绝不进仓库），自动提炼回复长度与口吻特征反哺四级拟稿引擎。

- **定时扫描与防漏**：每轮结束间隔 30 秒查一次（开 `STUDIO_INBOX_GET=1` 为 10 秒），首次从启用后开始，后续重叠查 5 分钟，断线最多补查 24 小时。
- **自动 `Get` 收到表情**：设置 `STUDIO_INBOX_GET=1` 后，只对启动后最近 5 分钟内的新真人私聊以本人身份添加 `Get` 表情，先查原消息与已有表情再登记去重，结果不确定不重发。
- **四级自动降级拟稿（`STUDIO_INBOX_DRAFTER=auto`）**：按 **Codex（`gpt-6.3-astra · xhigh`）→ Gemini（`agy` `gemini-4-neon-xhigh · xhigh`）→ GLM（`claude -p` 复用本机 `glm-settings.json`）→ 本地 Qwen（`llama-completion` `~/.persona-lark-studio/qwen.gguf` 离线兜底）** 顺序自动降级；也可指定逗号顺序或单一档位。所有档位仅通过 stdin 接收脱敏上下文（近 30 分钟最多 12 条 / 18 KB），禁用工具调用与联网并强校验真实模型标识；上游模型明确输出 `SKIP` 判不安全拟稿时立即终止提示人工处理，绝不降级硬编。生成后回读原聊，有变化自动丢弃。
- **纯寒暄安全自动回复**：`STUDIO_INBOX_SIMPLE=1` 仅对启动后 2 分钟内的独立问候/致谢短句用固定文案自动回复，同一私聊 30 分钟最多一次；上下文含业务内容、引用/编辑、待审批草稿或结果不明时退回确认卡。
- **外置只读取证插件（零侵入接入公司/团队系统）**：默认探测 `~/.persona-lark-studio/hooks/evidence`（或通过 `STUDIO_INBOX_EVIDENCE_HOOK` 指定），经 JSON stdin/stdout 返回只读核验依据与事实摘要供四级模型拟稿参考，不进 Git 仓、不暴露私有业务规则。示例脚本见 `templates/evidence-hook.example.sh`。
- **卡片原地改稿直发 / 精简重拟 / 换档重拟 / 稍后提醒（v1.3 新增）**：手机飞书 Card 2.0 内嵌可编辑输入框，微调文字后点「修改并发送」即以本人身份发出，并将「AI 原稿 vs 修改定稿」高权重回流进 `style_memory.json`；支持一键「精简重拟」「换档重拟」原地刷新卡片，或点「30分后提醒」到期自动重推（若期间本人已回自动取消）。
- **一键转 `@fast` 查证 / 一键建待办 / 手机快捷指令（v1.3 新增）**：私聊卡片支持一键派给硬只读 `@fast` 查证后自动回填证据并重拟草稿（带不可信数据隔离防间接 Prompt 注入）；一键创建飞书待办（未授 `task:task:write` 时无缝兜底写入本机 0600 `todos.json`）；指挥 Bot 新增 `/fast`、`/pm`、`/design`、`/dev`、`/review` 角色直派与 `/todo`、`/inbox`、`/triage`、`/help` 秒回快捷指令。
- **强确认底线**：确认发送仅以本人身份回复文字，不执行派活、审批或线上变更；本机 `inbox.json` 权限 0600，保留约 25 小时，停止进程即停止监控。
