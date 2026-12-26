# Persona Lark（飞书协同）

> **Persona 原生飞书协同扩展 & 本地纯 Go AI 协作中枢**（GitHub: [`xiao1icheng/persona-lark`](https://github.com/xiao1icheng/persona-lark) · 官网: [xiao1icheng.github.io/persona-lark](https://xiao1icheng.github.io/persona-lark/)）—— 一键安装即自动探测 Persona 动态端口并装好侧边栏扩展，提供 **Lark 客户端左侧栏 AppLink**、**开放式自定义 Agent 工作角色（支持一键 +1 扩容、专项模板与 Persona 双向同步）**、**Windows/macOS/Linux AI 模型与加密 API Key 配置向导**、老板全群需求不满雷达、个人私聊/群 `@我` 智能拟稿与四模型多账号池；同时支持零 Persona 依赖的 30 MB 独立轻量模式（macOS / Linux / Windows · MIT 开源）。

## 核心特性

- **全链路安全加固、可插拔模块化架构与实时 Persona 看板（v2.6.1）**：
  - **高可用与防脑裂全闭环**：严格隔离 Leader / Standby 生命周期（备机绝不执行开机清理、不消费飞书流与配额修改，升主自动拉起、失主即刻取消）；所有 Bot 外发统一收口 `GuardedBot` 写闸门与 Leader Epoch 代际围栏，杜绝紧急冻结与备机绕过；任务取消自动回刷并作废孤儿审批卡；实时在看板呈现 Persona 原生异步任务并修复 4 秒冷启动误判完成。
  - **跨进程原子并发安全与状态瘦身**：全仓 7 套文件锁统一收口至 `internal/fsatomic`（含 Windows `LockFileEx` 与符号链接防穿越），新增跨进程锁保护的 `config.Update` / `Config.Clone()` 彻底消除配置并发覆写与浅拷贝竞态；`state.json` 终态自动裁剪大卡片载荷并冷归档，`backup` 列表默认直读 `.sha256` sidecar，WAL 改末尾 O(1) seek 并支持崩溃半行隔离自愈与大行篡改精准报异常；Inbox 全部外部 `lark-cli` I/O 移出互斥锁。
  - **安全防线升维**：`ProbeHub` 严格限制仅对 loopback 地址发送本机 `hub.json` 令牌；macOS Keychain（`security -i`）、`pg_dump`（`PGPASSWORD`）与飞书大卡片（stdin）全面消除 `argv` 密文暴露；`main-brain-guard.mjs` 升级为动态工作区注入 + 写工具 Fail-Closed + Shell 解释器/管道写拦截；Inbox 红线风控升级 Unicode NFKC/去零宽字符归一化与 2 小时未回复回看窗，强制守住老板 `AlwaysReviewSenders` 与 VIP 雷达精准防误消警；`QuotaCoordinator` 串行协调配额并修复 `LimitModels` 跨模型误杀、409 版本清零与健康恢复困死。
  - **长远可插拔架构演进（零第三方依赖）**：提炼三大可插拔接口与注册表（`internal/channel`、`internal/executor`、`internal/store.Repository`），将 7 个超长核心文件拆分为 28 个 `≤ 900` 行内聚模块，侧边栏扩展 `extensions/lark-studio` 升级为 **Studio HTTP API 优先、离线只读兜底**，16 项对抗验证全部固化进全量 `-race` 回归测试。
- **全局 Persona 后台计划与交互审批同步飞书 + 号池配额自动摘除恢复 + 主脑防占线硬护栏（v2.6.0）**：
  - **全局后台计划与交互审批同步飞书**：自动巡检 Persona 后台任务与督办会话中等待确认的计划审批（`plan`）、交互提问（`interaction`）与待拍板任务（`needs_you`），实时推送飞书 Card 2.0 支持手机一键拍板回写；在 Persona 客户端处理完成后自动原地刷新飞书卡片；精准识别桌面端会话与多题/多选交互引导回原客户端确认，抑制非阻塞 Codex 限流建议弹窗，内置 `202/409` 状态处理与防重发死循环熔断器（Loop Breaker）。
  - **号池配额自动摘除 & 重置按基线自动回切默认首选模型（`quota-reconcile`）**：新增 `persona-lark quota-reconcile --status|--run` 与后台周期巡检，识别 OpenAI 余额耗尽与多平台号池额度见底，自动摘除已耗尽的 Persona Launcher 及 `/api/v1/model-config` 用途绑定并平滑切换备选；持久化不可变角色默认基线（RoleBaseline），待额度重置后严格按原默认优先级自动恢复首选模型与用途配置（乱序恢复不被次备抢位，降级线程追问自动切回原模型），防重复 Codex 备份目录遮蔽主号。
  - **主脑轻量化防占线硬护栏 + 防排队追问串线 + 取消定时进度卡刷屏 + 扩展专项角色模板**：内置零依赖 Node.js `PreToolUse` 硬护栏（`main-brain-guard.mjs`，原生兼容 AGY 与 Claude Code）与常驻主脑规则，拦截主脑直接调用原生子代理、重型构建/测试或直接改业务仓，确保主脑随时秒回不占线；修复排队追问串线，移除周期性任务进度卡推送以减少飞书噪音；侧边栏与 CLI 专项工作角色模板扩充至 6 套（新增 `@office` 办公与表格、`@oncall` 只读排障值守）。
- **零门禁一键免密直登 Persona & Lark 左侧栏 + 防误贴登录引导（v2.5.1）**：
  - **浏览器免密直登**：新用户安装后点击「立即打开 Persona」或运行 `persona-lark persona-login --target browser --open`，自动调用本机 Persona `POST /api/v1/auth/tokens` 签发独立可撤销的 `jd_...` 网页设备凭据（绝不暴露 `~/.persona/hub.json` 主密钥），经 `#token=` 自动登录并立即从地址栏擦除，彻底告别首次打开被登录页卡住的体验。
  - **Lark 左侧栏一次性安全换票（零凭据经外网）**：点「在 Lark 左侧栏打开」或运行 `persona-lark persona-login --target lark --open` 时，绝不把 Persona 凭据拼入 `applink.larksuite.com` / `applink.feishu.cn` 参数；而是通过本机 `127.0.0.1` 一次性 120s 短码跳转接口（支持 `HEAD` 预取不消费、并发防重放、无后台时自动起临时本地通道用完即退），让 Lark 内置浏览器也能一键免密直进工作台。
  - **一键复制专属登录链接与清晰防误贴指引**：macOS 桌面管家、Windows 三页签面板与 CLI 新增 `persona-lark persona-login --target copy`（「复制 Persona 专属登录链接」），并在全端文案中明确区分 Lark 入口链接与 Persona 登录链接，避免新用户误把 `applink` 粘贴进登录框。
- **开放式自定义 Agent 工作角色 + 动态端口防冲突 + 全平台 4 步上手（v2.5.0）**：
  - **自定义 Agent 工作角色团队**：不再锁死在「4 技术 + 1 产品 + 1 设计 + 2 审核 + 1 快手」。在 Persona 侧边栏「多模型与工作角色 → 工作角色团队」或桌面管家里，支持**一键 `+1` 按工种扩容**（如秒加 `@dev5/@dev6` 并自动交替异构配模）、**6 套专项开箱模板**（`@qa` / `@dba` / `@ops` / `@doc` / `@office` / `@oncall`）、**团队规模预设**（极简 2 人 / 标准 9 人 / 高配 13 人）及完全自定义增删改启停；有 Persona 时通过 `PUT /api/v1/model-roles` 自动双向同步（继承同组降级链），飞书直接发 `/dev5` 或 `/qa` 即可派活，任务队列下拉动态同步，Windows 独立模式同样按角色首选模型与只读边界执行。
  - **动态端口彻底防冲突**：不再写死 `18660` 或 `18770`——Persona Hub 地址优先从 `~/.persona/hub.json` 的真实 `listen` 端口动态解析与探测；本地 API 后台若 `18770` 被占用自动顺延至空闲回环端口并写入 `studio-runtime.json`，全端无感直连。
  - **安装包内嵌侧边栏扩展 + Lark 左侧栏一键直达 + 模型引导**：macOS / Linux 安装包直接内嵌预编译 `extensions/lark-studio`，安装与首次启动自动注册启用并弹出线性新手引导直达动态 Persona 控制台与 Lark/飞书客户端左侧主导航栏（AppLink）；Windows 安装向导与 3 页签控制面板新增完整 **「1. AI 模型与工作角色」** 配置（首选模型、DPAPI 加密 API Key、Codex/Claude CLI 快捷登录与角色扩容），数据目录统一升级为 `~/.persona-lark`（老用户自动平滑沿用 `~/.persona-lark-studio`，零数据丢失）。

- **并行任务中途精准纠偏（免排队止损 · 开箱内置铁律 · v2.4.5）**：
  - 同时推进任意多个并行任务或 WorkAgent（不限数量与命名）时，中途发出新想法或方向改动，无需等在途任务烧完 token 才返工：
  - **三重自动内置，下载安装即生效**：① Persona 侧边栏扩展（`extensions/lark-studio` v2.6.1）原生内置 `mid-flight-steer` 技能，Persona App/Web 直接对话也能自动触发；② 二进制 `init` / `service install` / `studio` / `bridge` 自动幂等同步该技能至 `~/.persona/assistant/.claude/skills/`（不改动 Persona 自动生成的 `CLAUDE.md`，与扩展和平共处）；③ 飞书主会话自动注入极精简纠偏铁律。
  - **双层快车道绕过并发排队**：支持显式 `/steer`（别名 `/纠偏`、`/改向`，绕过 5s 防抖秒发）、在途线程直接回复改向（即时 `InterruptSession` 中止旧回合、静默标 `steered` 不发红卡，同会话无缝续跑复用 worktree，纯进度询问绝不误打断）、排队任务原地合并更新置顶 `P0`（0 额外 token），以及跨任意多任务自然语言自动归因协调器（即使并发槽位全满也免排队直达 SuperAgent，附带最多 50+60 条 `<in_flight_tasks>` 与 Persona App 活跃会话快照，只调受影响子集、绝不打扰无关任务）。
- **Persona 原生侧边栏扩展「飞书协同」（`extensions/lark-studio` v2.6.1）**：
  - 彻底移除旧 `127.0.0.1:18770` 独立静态网页，统一收敛至 Persona Hub 侧边栏与手机 App，直接提供四大入口与新用户零终端引导：**「飞书桥接与知识库」**（离线一键拉起本地后台、未初始化自动展开 3 步引导且支持单 Bot 起步、直接粘贴链接增删飞书知识源并切换角色权限、带二次确认切换全局模型路由、紧急外发写闸门、云端知识库同步、SHA-256 审计链核验、系统体检与早晚报预览）、**「消息与老板雷达」**（顶部 3 页签分离待处理/雷达/规则、原生 Switch 开关、原生回复框合并单一「发送回复」按钮、通讯录按姓名模糊搜人直选、详情页一键转总管排查或加入待执行任务队列、免打扰时段仅 P0 穿透、本地风格自学习样本可视增删、真实飞书群下拉筛选）、**「任务队列看板」**（原生 Stepper 实时热调同时执行并发数 1–16、Switch 控自动派发、等待队列上限、4 页签分离待执行/执行中/待拍板/已完成、置顶插队与重试）、**「多模型账号池」**（四平台一键弹浏览器 OAuth / 密文存 Key），并在首页挂载 **「飞书与雷达 · 今日概况」** 实时卡片。
- **持久化待执行任务队列与并发热调节（Persona 侧边栏 + 飞书 `/queue`）**：
  - 支持在页面实时热调**同时执行并发槽位（`1–16`，扩容秒级唤醒、缩容柔性收敛不强杀在途任务）**与**等待队列上限（`0=不限`，满员自动转存暂存区绝不丢单）**，以及一键暂停/恢复派发；
  - 支持 `backlog / queued / running / waiting / finished` 五态流转、优先级（`P0/P1/P2`）与手动排序、同目录写锁跳过防队头阻塞、`waiting` 等人工拍板时自动让出并发槽位（保留目录写锁）以及服务重启后未开工排队任务自动续跑；飞书指挥 Bot 同步提供 `/queue`、`/queue size <1-16>`、`/queue cap <0-200>`、`/queue pause|resume` 与 `/queue add`（`/backlog`）。
- **老板全群需求与不满雷达（免拉 Bot 进群 · 未 `@我` 也能捕获 · 同群已闭环自动消警）**：
  - 使用个人 `lark-cli` 身份静默扫描全群重点关注人发言，无需把机器人拉进群；即使对方未 `@我`、仅表达对现有需求实现的不满或附带截图，也会合并连发消息并拉取群内上下文做 `P0 / P1 / P2` 三档研判（纯「收到/OK」0 LLM 静默折叠并留 48h 备查）。
  - 命中 `P0` 立即推送红色老板雷达卡（附直达原群 AppLink），超时未回复自动触发飞书应用内加急 DING（默认 10 分钟，可配）；若同群已有同事明确接手/修复或老板本人确认解决（且后续无二次追问），自动消警取消假 DING；支持免打扰时段内仅老板 P0 与故障词穿透提醒。
- **四模型多账号自动切号池（Gemini / Codex / Claude / 智谱 GLM）**：
  - 统一纳管四平台多账号并原生互通 Persona `agy@<id>`，遇到 429 / 额度耗尽 / 529 过载按错误类型分级冷却，优先切同族备号，同族全冷却时自动携带 `git status / diff` 现场跨模型原地续办（详见 [docs/MULTI_ACCOUNT_FAILOVER.md](docs/MULTI_ACCOUNT_FAILOVER.md)）。
- **多轮不断链上下文 & 群纯确认 0 LLM 自动点 OK（v2.0.2）**：
  - 私聊/群聊拟稿不再因中间穿插表情、卡片、语音或转发而截断历史，活跃对话窗口拓宽至 **3 小时总跨度 / 45 分钟间隔**、保留 **私聊 16 条 / 群聊 24 条**并附 `HH:MM` 时间点，自动回溯被引用原消息（本地优先 + 只读拉取 + 同会话与脱敏守卫），去掉客服套话并把历史风格样本提至 6 条。
  - 群聊 `@我` 的纯确认/正在看/致谢短消息（如 `@我 好的 正在看`）支持 **0 LLM 自动点 OK 表情 / 极短礼貌直回 / 人工审核**三档切换（开启智能直回时默认自动点 OK，失败自动降级人工确认卡，受必审联系人、问句、红线词与多人 `@` 硬闸门保护）；同步补齐 `claude` 档位进入私聊自动直回白名单。
- **纯 Claude Code 开箱即用（v2.0.1 · 零 GLM / 零 Persona 依赖）**：
  - 电脑里只需安装官方 `claude` CLI + `lark-cli`，无需 GLM 配置与 Persona 底座即可全链路可用：独立模式写权限审批后自动启用 `bypassPermissions`（只读锁 `plan`）并经 `stdin` 传参防注入；私聊/群 `@我` 升级五级拟稿链（内置原生 `claude` 档，零工具调用并透传 `ANTHROPIC_*` 鉴权）；`second-review` 接入 `claude` 纯文本只读二审；控制台新增 `claude 优先` 一键路由；`doctor` 与环境体检针对独立模式/单 CLI 用户不再误报红黄灯。
- **五类内置结构化角色提示词 & Token 深度控费（v2.0.0）**：
  - 内置统一提示词契约库（`internal/prompts`），覆盖**安全栅门（含独立兜底模式自动红线注入与 `/triage` 防注入）、产品逻辑梳理（`/pm` 六维度 + `Given/When/Then`）、UI 设计与真截图 ≥90% 还原度走查（`/design`）、S/M/L 分级技术实现（`/dev`）、红队对抗审查与返工核销闭环（`/review`）**。
  - **自动 `@fast` 轻量分流**：单行、纯只读、无写意图的短查询自动分流至硬只读 `@fast` 并收窄至 `observer` 最小知识库，不再背负重型主脑上下文；含写/改代码/需求/设计/审批意图则严格保底回落 `main`。
  - **拟稿降档与 Codex 池限额精准退避**：默认拟稿档位降至 `medium`（Codex `gpt-6.3-astra · medium` → `gemini-4-neon-medium` → GLM → 本地离线 Qwen），失败诊断合并捕获 `stderr + stdout + 超时`，连续失败按阶梯冷却退避（`1m→5m→15m→30m` / `30m→60m→120m`），并给 `claude -p` 子进程注入 `CLAUDE_HOOK_JUDGE_MODE=true` 避免触发外部 Stop Hook 死循环；`second-review` 附带全局变更文件全览并对超 240KB Diff 做 UTF-8 安全截断显式告警。
- **私聊智能直回 & 群聊 `@我` 分层静音治理（v2.0.0）**：
  - 群聊 `@我` 支持防误判发件人、忽略 `@所有人`、按群设置「只跟进关注群 / 静音免打扰群」分级治理。
  - 个人私聊新增**红线守卫智能直回**：经硬红线门禁（必审老板/重要联系人名单、敏感/资金/生产/权限关键词、附件过滤）+ 模型二次分级 `[AUTO]/[REVIEW]` 双向放行后，低风险日常对话可自动回复并附纯文本回执，高风险与必审联系人一律拦截弹强确认卡。
- **双运行模式 & 任务中途自动续办（v1.8 → v2.0）**：
  - `standalone` 独立轻量模式（约 30MB，零 Persona 依赖）：直接驱动本机 `codex`（支持多账号池自动轮转）/ `agy` / `claude` / `codebuddy` CLI 完成研发与问答，写操作带飞书 Card 2.0 强审批。
  - `auto_fallback` 自动容灾模式：优先连 Persona Hub 多角色并行编排，Persona 离线/超载时自动接力切回独立轻量引擎，支持任务中途跨引擎无缝交接续办（Handoff）。
- **防脑裂可靠投递 + 写闸门 + 不可篡改审计 WAL（v1.7 → v1.9）**：
  - 跨进程文件锁（Unix `flock` / Windows `LockFileEx`）+ 6 态持久化 Outbox（`pending / sending / sent / verified / unknown / dead`）+ 幂等键 `PayloadHash` 冲突拦截。
  - **单写者 Leader 租约与代际围栏（Epoch Fencing）**：防止误启多实例导致脑裂重发，退出时自动释放租约。
  - **紧急外发写闸门**：控制台一键进入只读冻结态，暂停自动外发，同时后台继续执行**只读回读对账**与**会话尾部指纹找回**（自动恢复未拿到 `message_id` 的超时消息，绝不重复发卡）。
  - **SHA-256 哈希链投递审计 WAL**：按月追加落盘 `journal/delivery-YYYY-MM.jsonl`，支持控制台与 CLI `journal --verify` 一键验伪。
- **双 Bot 读写分轨（免公网）**：指挥 Bot 走官方长连接接任务与 Card 2.0 交互，只读日报 Bot 专责四合一早晚报、周报、未读实证分拣拍板卡与 P0 加急告警。
- **四合一早晚报 & 外置只读钩子（v1.7）**：聚合 Persona 任务、外置只读工单/看板钩子、私聊/待办与系统健康度，内置 90 分钟休眠补跑窗口、28 KB 二级压缩与 `hooks/digest` 外置扩展。
- **Codex 多账号池 + 60 分钟防抖熔断（v1.7）**：自动发现多套 Codex 账号配置并按错误类型分级冷却轮转；主模型配额触线自动降级并在 60 分钟驻留期内避免抖动回切。
- **群消息增量归档 & 零依赖本地 BM25 知识库（v1.4 → v1.7）**：持续归档关注群消息与修订历史，自动投影至本地 Markdown 知识库供毫秒级中英文 BM25 检索；并支持零 Persona 依赖的 S/M/L 门禁异构只读代码二审（`second-review`）。
- **全平台原生安全与零泄露硬门禁（v1.9 → v2.6.1）**：macOS Keychain（`security -i` stdin）/ **Windows DPAPI** / Linux AES-256-GCM 三级密钥保护；Windows 原生 Win32 JobObject 无黑窗进程树强杀、无黑窗 `schtasks` 后台服务与零依赖 WinForms 中文 GUI 安装向导；`127.0.0.1` 随机 Session Token 守卫、非回环 `ProbeHub` 令牌隔离 + 构建期 273 文件零泄露硬门禁（`leak-check`）。
- **飞书云端知识库按角色增量同步**：支持增量同步飞书 Wiki 空间 / Docx / Drive 文件夹与本地 Markdown 目录，自动脱敏密钥/Token/JWT/本机路径并按源构建零依赖 BM25 索引，检索时实时按 `config.json` 校验角色授权并附带原文链接与过期提醒（`kb-sync` / `kb-query` / `/kb`）。
- **Persona 官方侧边栏扩展（`飞书协同` v2.6.1）**：配套 `extensions/lark-studio`，直接嵌入 Persona App / Web 侧边栏，优先通过本地 Studio HTTP API 通信（离线优雅降级只读本地文件），原生内置 `mid-flight-steer` 并行任务中途纠偏技能，提供「消息与老板雷达」「任务队列看板」「多模型账号池」「飞书桥接与知识库」四大原生页面（含一键拉起本地后台与 3 步首次引导），并向主脑提供只读云端/本地知识检索（`larkstudio_kb_query`）等 MCP 工具。

## 使用前提（分享给他人前必看）

1. **飞书 / Lark 开放平台应用**：自建企业应用（推荐指挥 Bot + 只读日报 Bot 双应用，开启长连接事件订阅，无需公网域名）。
2. **基础运行时**：本机已安装 Node.js 20+ 与 `@larksuite/lark-cli`（用于飞书认证与消息收发）。
3. **AI 后端（二选一）**：
   - **独立轻量模式（推荐新手 / Windows）**：安装并登录 `codex`、`claude`、`agy`、`codebuddy` 任意一款本地 CLI 即可直接开工。
   - **完整多角色编排模式**：在 macOS / Linux（或 Windows WSL2）安装 Persona Hub。

## 快速开始

### 方式一：Persona 用户（推荐 · 安装包自动装好侧边栏 + 零终端上手）

1. 下载对应平台安装包（macOS `.dmg` / Linux `.tar.gz` 已内嵌预编译「飞书协同」扩展），安装并打开 **Persona Lark**；程序会自动探测本机 Persona 动态端口、自动注册并启用侧边栏扩展，并弹出首次引导直达 Persona 控制台或 Lark 客户端左侧主导航栏。
2. 在 Persona 侧边栏打开 **「飞书协同 → 飞书桥接与知识库」** 完成机器人绑定，并在 **「多模型与工作角色」** 配置模型账号与自由增删/扩容自定义 Agent 工作角色。

### 方式二：Windows / 命令行用户（4 步交互向导 · 含 AI 模型配置）

```bash
# 编译单二进制（纯 Go 标准库，零外部依赖）
go build -o dist/persona-lark ./cmd/persona-lark

# 运行 4 步交互式初始化向导（环境与模型自检 + AI 模型与角色配置 + 绑定机器人 + 后台服务与侧边栏）
./dist/persona-lark init

# 单独配置 AI 模型、加密 API Key、团队规模预设或一键 +1 扩容工作角色
./dist/persona-lark setup-model --status
./dist/persona-lark setup-model --primary-provider claude --scale-role dev --add-template qa

# 动态探测 Persona 真实端口、自动安装/修复侧边栏扩展并输出 Lark 客户端左侧栏 AppLink
./dist/persona-lark setup-sidebar

# 一键免密直登 Persona 控制台 / Lark 左侧栏，或生成本机专属登录链接供剪贴板粘贴
./dist/persona-lark persona-login --target browser --open
./dist/persona-lark persona-login --target lark --open
./dist/persona-lark persona-login --target copy

# 查看或立即执行一次 Persona 号池配额巡检与自动摘除 / 恢复原默认模型
./dist/persona-lark quota-reconcile --status
./dist/persona-lark quota-reconcile --run

# 启动本地后台 API 服务（127.0.0.1，端口被占用自动顺延）
./dist/persona-lark studio

# 运行 8 项端到端健康体检
./dist/persona-lark doctor

# 运行双 Bot 桥接引擎（带 Leader 租约与自动回读对账）
./dist/persona-lark bridge

# 查询并核验投递审计 WAL（SHA-256 哈希链）
./dist/persona-lark journal --verify

# 免 Persona 独立轻量模式直接执行一次任务
./dist/persona-lark standalone-run --prompt "检查当前仓库测试状态" --cwd . --readonly=true

# 同步云端知识库并按角色授权检索
./dist/persona-lark kb-sync
./dist/persona-lark kb-query --query "发版规范" --scope all --role main

# 执行构建期零泄露打包门禁
./dist/persona-lark leak-check
```

Windows 用户解压 Release 压缩包后，直接双击 `Install-Wizard.bat` 启动原生中文图形安装向导（免管理员 UAC，可直接选择首选 AI 模型与工作角色规模预设，装完自动弹出 3 页签桌面控制面板完成 API Key / 机器人 / 侧边栏接入）。

## 打包发行

```bash
# macOS (.app + .dmg + SHA256SUMS)
./packaging/build-macos.sh

# Linux (amd64 / arm64 .tar.gz + SHA256SUMS)
./packaging/build-linux.sh

# Windows (amd64 / arm64 .zip，含 WinForms 中文 GUI 向导 + SHA256SUMS)
./packaging/build-windows.sh
```

推送 `v*` 标签到 GitHub 时，`.github/workflows/release.yml` 还会自动执行零泄露门禁 + 全量 `-race` 竞态单测，并同步产出 macOS `.dmg`、Linux `.tar.gz`、Windows `.zip` 与 Inno Setup `.exe` 安装包。

## 版本演进

- **v2.6.1（最新签发 Release）**：**全方位代码审查对抗加固 + 零依赖可插拔模块化架构升级 + 实时 Persona 异步看板** —— 完成全仓 16 项对抗验证闭环（8 项 P0 + 9 项 P1 全修并入 `-race` 回归）：严格隔离 Leader / Standby 生命周期与 `GuardedBot` 写闸门全覆盖、统一全仓 7 套文件锁至 `internal/fsatomic`（含 Windows `LockFileEx` 与符号链接防穿越）、`config.Update`/`Clone` 消除跨进程覆写与竞态、WAL 末尾 O(1) seek 与崩溃半行自愈、`state.json` 终态裁剪冷归档、`backup` 列表直读 `.sha256` sidecar；安全升级涵盖 `ProbeHub` 严格 loopback 令牌隔离、消除 `argv` 密文暴露、`main-brain-guard.mjs` 动态工作区 Fail-Closed 护栏、Inbox 红线 NFKC/去零宽归一化与 2h 回看并移出锁外 I/O、老板 `AlwaysReviewSenders` 与 VIP 雷达防误消警、`QuotaCoordinator` 串行协调修复 `LimitModels`/409/健康恢复缺陷；架构侧提炼 `ChannelAdapter` / `Executor` / `Repository` 三大可插拔接口、将 7 个超长核心文件拆分为 28 个 `≤ 900` 行内聚模块、侧边栏扩展升级为 Studio HTTP API 优先（实时对接 `/api/overview`、`/api/config`、`/api/inbox` 契约）并同步支持看板呈现实时 Persona 异步任务。
- **v2.6.0**：**全局 Persona 后台审批同步飞书 + 号池配额自动摘除/按基线回切默认模型 + 主脑防占线硬护栏 + 6 套专项角色模板** —— 新增全局后台计划/交互/`needs_you` 审批转发飞书卡片与原地回写闭环（支持外部已审自动刷新、桌面/多题精准路由、Codex 限流噪点抑制、`202/409` 处理与防死循环熔断）；新增 `quota-reconcile` 自动摘除耗尽 Persona Launcher 与 `/api/v1/model-config` 用途绑定并在配额重置后严格按不可变基线（RoleBaseline）自动恢复首选模型（防次备抢位、降级线程追问自动复原、防重复 Codex 备份目录遮蔽主号）；内置零依赖 Node.js `PreToolUse` 主脑防占线硬护栏（兼容 AGY / Claude Code）、修复排队追问串线并取消周期性任务进度卡刷屏；专项工作角色模板新增 `@office`（办公与表格）与 `@oncall`（只读排障值守）并同步升级 `extensions/lark-studio` 至 `v2.6.0`，同步强化内置 `@pm/@design/@dev` 无原型先出原型质量门禁。
- **v2.5.1**：**零门禁一键免密直登 Persona & Lark 左侧栏 + 防误贴登录引导** —— 新增 `POST /api/persona/handoff` 与 `GET/HEAD /open-persona` 一次性本地安全换票通道、`persona-lark persona-login --target browser|lark|copy` 子命令与主密钥防泄露双重硬门禁；macOS 桌面管家 / Windows 面板 / Linux 安装脚本全面切至一键免密打开并新增「复制 Persona 专属登录链接」按钮，未启后台时自动启用本机临时一次性通道，彻底解决新用户首次打开被登录页卡住或误贴 `applink` 的痛点。
- **v2.5.0**：**更名 Persona Lark + 开放自定义 Agent 工作角色 + 动态端口发现 + 内嵌侧边栏扩展 + Windows 模型向导** —— 告别 18660 / 18770 端口写死冲突，安装包自带 `extensions/lark-studio` 自动装配并生成 Lark 左侧栏入口，支持自由增删与一键 `+1` 扩容工作角色并与 Persona 双向同步。
- **v2.4.5**：**任意多任务中途精准纠偏（免排队止损 · 开箱内置铁律）+ 全平台桌面友好交互** —— 将精简纠偏铁律直接打进代码并三端自动生效（Persona 扩展原生 `skills/mid-flight-steer` + 二进制启动/安装幂等同步 + 飞书主会话精简注入，人人下载安装即自带，无需手工配置）；支持任意数量与命名的并行在途任务（泛化序数/范围正则匹配与 50+60 项快照上界并提示调 `agents_list` 查全量），飞书 Bridge 内置双层中途纠偏快车道（显式 `/steer` 免 5s 防抖、线程回复即时 `InterruptSession` 止损并静默标 `steered` 防红卡、排队任务 0 token 原地更新置顶 `P0`、满槽免排队协调器精准只调受影响子集、不扰无关任务）。
- **v2.4.2**：**全平台友好桌面安装交互升级（macOS 原生桌面管理器 + Linux 交互安装器）** —— macOS `.app` 升级为原生桌面弹窗控制面板（实时看运行状态、一键启停/重启、进入终端向导与健康体检，关闭弹窗不杀后台服务）；Linux 新增交互式 `install.sh` 与保留配置的安全 `uninstall.sh`（自动检测 `systemd --user` 并配置双服务，失败自动降级后台守护），补充 CI `bash -n` 语法门禁。
- **v2.4.1**：**Windows 无黑窗控制台与双开机静默后台服务** —— 新增零依赖原生 WinForms 图形控制面板（`LarkStudio-Panel.ps1` + `LarkStudio-Panel.vbs`）及双无黑窗 `schtasks` 后台服务（Bridge + Studio API），双击 `.exe` 不再卡死黑框控制台、关闭面板绝不中断后台服务；新增 `service install/stop/status` 与 `doctor --test-card`，补充 CI PowerShell AST 语法门禁。
- **v2.4.0**：**彻底移除 `18770` 独立静态网页 + Persona 3 步零终端引导与一键拉起后台** —— 删除旧 176 KB 独立网页前端，`127.0.0.1:18770` 收敛为纯本地回环 API（非 API 请求一律返回 404 JSON）；Persona 侧边栏 4 页离线态统一支持「一键启动本地后台」，首次未配置自动展开 3 步引导（环境自检 → 单 Bot 起步、日报 Bot 选填 → 注册 Bridge + Studio API 双开机常驻服务并发测试卡），补齐原生知识库链接增删/角色切权与全局模型路由切换；同步新增无 Persona 纯命令行 `persona-lark-studio init` 3 步交互向导。
- **v2.3.0**：**持久化待执行任务队列看板 + 并发槽位实时热调节** —— 新增 Persona 侧边栏第 4 导航页「任务队列看板」（原生 Stepper 热调并发 1–16、Switch 暂停派发、等待队列上限与 4 页签视图）及飞书 `/queue` 系列快捷指令；支持扩容秒级唤醒与柔性缩容不强杀、满员自动转存暂存区、`waiting` 等待拍板自动让槽、同目录写锁跳过防队头阻塞、老板雷达一键入队以及重启不丢排队任务。
- **v2.2.0**：**P0 体验闭环升级（自动消警 + 搜人 + 转总管 + 免打扰 + 风格管理 + 运维自救）** —— 老板雷达新增同群同事已答/老板确认解决自动消警（二次追问自动重新激活防误消）、飞书通讯录按姓名/邮箱模糊搜人直选、详情页一键带原话与摘要转 Persona 总管开工排查；新增夜间/周末免打扰时段（Quiet Hours，普通消息静默暂存，仅老板 P0 与故障词穿透）；Persona「规则与群聊」新增本地风格自学习样本查看/删坏样本/自定义规则，「飞书桥接与知识库」新增紧急写闸门开关、知识库同步、WAL 验伪、系统体检与早晚报预览。
- **v2.1.x**：**Persona 原生「飞书协同」体验 + 老板全群需求不满雷达 + 四模型号池** —— 扩展正式更名展示为「飞书协同」，新增 Persona 原生侧边栏「消息与老板雷达」（3 页签分离、Switch 开关行、Composer 合并单一发送按钮、真实飞书群下拉管理、首页「飞书与雷达 · 今日概况」卡片）；新增老板全群静默雷达（免拉 Bot 进群、未 `@我` 捕获、P0/P1/P2 分级、10 分钟未回复自动应用内加急 DING、独立提醒 Bot 通道槽位）；整合四模型（Gemini / Codex / Claude / GLM）多账号自动切号与 Persona `agy@<id>` 互通。
- **v2.0.2**：**长对话不断链 + 群纯确认自动点 OK** —— 消除表情/卡片/语音导致的上下文断链，活跃对话窗口放宽至 3 小时（相邻 45 分钟）、轮数扩至私聊 16 条 / 群聊 24 条并附 `HH:MM` 时间点与被引用原消息回溯；新增群聊 `@我` 纯确认短消息确定性识别（0 LLM 调用、默认自动点 OK 表情，支持控制台及 `/inbox ack react|reply|manual|auto` 一键切换，点表情失败自动回退人工审核卡）；修复 `claude` 档位私聊自动直回白名单遗漏。
- **v2.0.1**：**纯 Claude Code 全链路开箱兼容** —— 补齐无 GLM / 无 Persona 场景下纯 Claude 用户的 5 处核心体验：独立轻量引擎审批后写权限（`bypassPermissions`）与 `stdin` 安全传参、私聊/群 `@我` 原生 `claude` 拟稿档位（五级链 `codex → gemini → claude → glm → qwen`）、`second-review` 接入 `claude` 零工具只读二审、控制台 `claude 优先` 一键路由预设，以及 `doctor`/环境检测适配独立模式与单 AI 引擎自动绿灯。
- **v2.0.0**：**全能工作总控台与精细控费升级** —— 新增云端知识库按角色增量同步（`kb-sync`/`/kb`）；私聊红线守卫智能直回（含必审联系人名单与纯文本回执）+ 群聊 `@我` 分层关注/静音治理；五类内置结构化角色提示词契约（安全栅门 / `/pm` / `/design` / `/dev` / `/review`）与独立模式安全红线封装；自动 `@fast` 轻量只读分流、拟稿 `medium` 降档、Codex 账号池 `stdout+stderr` 限额精准识别与阶梯冷却退避、`second-review` 全局文件全览与 240KB UTF-8 安全截断显式告警、`/triage` 防注入加固。
- **v1.9.0**：**可靠投递与跨平台深度加固** —— 单写者 Leader 租约代际围栏（防脑裂）、紧急外发写闸门、幂等键 `PayloadHash` 冲突拦截、SHA-256 哈希链投递审计 WAL（UI/API/CLI 核验）、后台自动只读回读对账与会话尾部指纹找回无 ID 超时消息；Windows 原生 DPAPI 密钥库、Win32 JobObject 无黑窗进程树强杀、npm/WinGet/Scoop `.cmd/.exe` 自动寻路、无黑窗 `schtasks`、零依赖 WinForms 中文 GUI 安装向导、Inno Setup `.iss` 与 GitHub Actions 多平台发版 CI。
- **v1.8.0**：**任务中途跨引擎自动续办（Task Handoff）**、**30MB 零 Persona 独立轻量引擎（Standalone Runner）**、首批 Windows 交叉编译与跨平台文件锁/磁盘水位/排空标记支持。
- **v1.7.0**：跨进程 `flock` + 6 态 Outbox 发后回读核验、四合一早晚报（含外置只读工单钩子 + 90m 补跑 + 28KB 二级压缩）、Codex 多账号池自动轮转、60 分钟防抖配额熔断、群聊增量归档投影 `localkb`、零 Persona 独立异构只读代码二审（`second-review`）。
- **v1.6.0**：飞书多模态附件下载与合并转发自动展开、群聊 `@我` 拟稿确认开关、按联系人分语气预设与一键静音名单、手机端 `/cwd` `/new` `/history` 指令、控制台 SSE 实时推送流 + 在线脱敏日志查看器。
- **v1.5.0**：持久化可靠 Outbox 断线重试队列、Card 2.0 `DeltaCoalescer` 流式合批刷卡、P2P 休眠补捞、群聊 `@机器人` 白名单灰度、nvm/Homebrew 自动探路与炭黑/浅色双主题 UI。
- **v1.4.0**：P0/P1 加急 DING 降级链（`phone → sms → app`）、Card 2.0 28 KB 限额、零 LLM 成本 S/M/L Diff 风险分级、保守磁盘 GC、零依赖中英文 BM25 本地检索与 `Nice=10` 节能。
- **v1.1 → v1.3**：12s 连发防抖合并、本地脱敏风格自学习、Card 2.0 原地改稿直发、外置只读取证钩子协议、`@fast` 只读查证回填与飞书/本机双轨待办。

## 个人私聊智能卡片与本地风格自学习

运行 Studio 时设置 `STUDIO_INBOX_PROFILE` 为已登录的个人 Lark CLI profile（默认不开启，与 bridge 任务通道分离）。需要个人私聊搜索、读取、回复权限；机器人仅用于向本人发确认卡，并启用长连接回调 `card.action.trigger`（回调不可用时也可在 Persona 侧边栏「飞书协同 → 消息与老板雷达」直接点确认/忽略）。

```sh
STUDIO_INBOX_PROFILE='<profile>' \
STUDIO_INBOX_DRAFTER=auto \
STUDIO_INBOX_SIMPLE=1 \
STUDIO_INBOX_DEBOUNCE_SEC=12 \
./dist/persona-lark studio
```

- **连发防抖合并（`STUDIO_INBOX_DEBOUNCE_SEC=12`）**：同一私聊对方连续发多条消息时等待静默窗口后再合并拟稿（最长等待上限 45 秒防饿死）；若静默期内本人已回复则直接取消拟稿。
- **本地脱敏风格自学习**：持续统计采纳率并在本人直接回复后对比「AI 原稿 vs 本人真实回复」，经 11 类隐私/凭证/线上变更/Prompt 注入过滤后写入本机 `~/.persona-lark-studio/style_memory.json`（权限 0600，绝不进仓库）。
- **五级自动降级拟稿（`STUDIO_INBOX_DRAFTER=auto`）**：按 **Codex（默认 `gpt-6.3-astra · medium`，支持 `STUDIO_INBOX_CODEX_EFFORT` 覆盖）→ Gemini（默认 `gemini-4-neon-medium · medium`）→ Claude（原生 `claude -p`，零 GLM 依赖，支持 `STUDIO_INBOX_CLAUDE_MODEL`）→ GLM (`claude -p --settings glm-settings.json`) → 本地 Qwen (`llama-completion` 离线兜底)** 顺序自动降级；全档位禁用工具调用与联网，上游明确输出 `SKIP` 时立即终止交由人工处理。
- **红线守卫智能直回（可选开启）**：私聊经硬红线门禁（必审老板/重要联系人名单、敏感/资金/权限/生产词、附件检查）+ 模型二次分级 `[AUTO]/[REVIEW]` 双向放行后可自动直回并发送纯文本回执；群聊 `@我` 支持按群关注/静音分层治理且永远坚持强确认不自动直发。
- **外置只读取证插件**：默认探测 `~/.persona-lark-studio/hooks/evidence`（JSON stdin/stdout），零侵入接入内部工单/数据只读核验，示例见 `templates/evidence-hook.example.sh`。
- **强确认底线**：确认发送仅以本人身份回复文字，不执行派活、审批或线上变更；本机 `inbox.json` 权限 0600，停止进程即停止监控。
