package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/alerts"
	"github.com/xiao1icheng/persona-lark/internal/archive"
	"github.com/xiao1icheng/persona-lark/internal/backup"
	"github.com/xiao1icheng/persona-lark/internal/bridge"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/cliupd"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/difftier"
	"github.com/xiao1icheng/persona-lark/internal/digest"
	"github.com/xiao1icheng/persona-lark/internal/diskgc"
	"github.com/xiao1icheng/persona-lark/internal/doctor"
	"github.com/xiao1icheng/persona-lark/internal/inbox"
	"github.com/xiao1icheng/persona-lark/internal/kbsync"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/leakgate"
	"github.com/xiao1icheng/persona-lark/internal/localkb"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/scheduler"
	"github.com/xiao1icheng/persona-lark/internal/secondreview"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/service"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"github.com/xiao1icheng/persona-lark/internal/studio"
	"github.com/xiao1icheng/persona-lark/internal/teamcollab"
	"github.com/xiao1icheng/persona-lark/internal/triage"
)

var Version = "v2.6.0"

func main() {
	if len(os.Args) < 2 {
		handleNoArgLaunch()
		return
	}
	sub := os.Args[1]
	args := os.Args[2:]
	switch sub {
	case "init":
		runInit(args)
	case "setup-model":
		runSetupModel(args)
	case "setup-sidebar":
		runSetupSidebar(args)
	case "persona-login":
		runPersonaLogin(args)
	case "studio":
		runStudio(args)
	case "bridge":
		runBridge(args)
	case "triage":
		runTriage(args)
	case "digest":
		runDigest(args)
	case "account-pool":
		runAccountPool(args)
	case "codex-pool":
		runCodexPool(args)
	case "quota-reconcile":
		runQuotaReconcile(args)
	case "archive-sync":
		runArchiveSync(args)
	case "second-review":
		runSecondReview(args)
	case "standalone-run":
		runStandaloneCLI(args)
	case "journal":
		runJournal(args)
	case "alert":
		runAlert(args)
	case "doctor":
		runDoctor(args)
	case "cli-update":
		runCLIUpdate(args)
	case "backup":
		runBackup(args)
	case "service":
		runService(args)
	case "diff-tier":
		runDiffTier(args)
	case "disk-gc":
		runDiskGC(args)
	case "kb-search":
		runKBSearch(args)
	case "kb-sync":
		runKBSync(args)
	case "kb-status":
		runKBStatus(args)
	case "kb-query":
		runKBQuery(args)
	case "team-collab":
		runTeamCollab(args)
	case "leak-check":
		runLeakCheck(args)
	case "version", "-v", "--version":
		fmt.Printf("persona-lark %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令：%s\n\n", sub)
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Println(`Persona Lark — 把多模型 AI 团队与飞书协同装进你的工作流

用法:
  persona-lark init [--home <dir>] [--non-interactive ...]
                                 4 步交互式初始化向导（环境自检 + AI 模型与角色配置 + 绑定飞书机器人 + 后台服务与侧边栏）
  persona-lark setup-model [--home <dir>] [--status] [--json] [--exec-mode ...] [--primary-provider ...] [--api-key-env ...] [--role-preset ...] [--scale-role ...]
                                 检测本机 AI 模型 CLI、配置首选模型/加密 API Key、切换团队规模与一键扩容工作角色
  persona-lark setup-sidebar [--home <dir>] [--extension-dir <dir>] [--status] [--json]
                                 动态探测 Persona 真实端口（防 18660 冲突）、自动安装/启用侧边栏扩展并生成 Lark 客户端左侧栏 AppLink
  persona-lark persona-login [--home <dir>] [--target browser|lark|copy] [--open] [--json]
                                 本机免密直登 Persona 控制台 / Lark 左侧栏（一次性安全换票），或一键生成专属登录链接供粘贴
  persona-lark studio [--port 18770] [--home <dir>]
                                 启动 127.0.0.1 本地后台 API（端口被占用自动顺延）与飞书监控服务
  persona-lark-studio bridge [--home <dir>]
                                 运行双 Bot 常驻桥接引擎（支持 SIGHUP/SIGTERM --drain 排空）
  persona-lark-studio triage [--home <dir>] [--push] [--heuristic-only]
                                 运行未读实证分拣（默认调用 Persona 主脑核验，加 --push 经只读日报 Bot 发卡）
  persona-lark-studio digest [--home <dir>] [--slot morning|evening|weekly] [--preview] [--push]
                                 生成或推送四合一早晚报（Persona任务 + 云效未完结 + 私聊/待办 + 系统健康，带回读防重）
  persona-lark-studio account-pool [--home <dir>] [--provider all|codex|claude|gemini|glm] [--reset <id|all>] [--strategy priority|round_robin] [--add ...] [--remove <id>]
                                 管理四模型（Codex / Claude / Gemini / GLM）多账号自动切号池与分错冷却状态
  persona-lark-studio codex-pool [--home <dir>] [--reset <id|all>]
                                 查看或重置 Codex 多账号池轮转与分错冷却状态（兼容别名）
  persona-lark-studio quota-reconcile [--home <dir>] [--status] [--run] [--json]
                                 查看或立即执行 Persona 号池配额自动摘除与额度重置自动恢复
  persona-lark-studio archive-sync [--home <dir>] [--lookback 24h]
                                 增量归档关注群消息与修订历史，并自动投影至本地 Markdown 知识库
  persona-lark-studio second-review [--repo .] [--base <ref>] [--head <ref>] [--provider auto|codex|agy|gemini|claude|glm|codebuddy] [--force]
                                 独立异构只读代码二审（零 Persona 依赖，内置 S/M/L 门禁与四模型多号池自动容灾）
  persona-lark-studio standalone-run --prompt <文本> [--cwd .] [--readonly=true] [--provider auto|codex|agy|gemini|claude|glm|codebuddy]
                                 免 Persona 独立轻量引擎直接执行任务（支持四模型多号池轮转与流式容灾）
  persona-lark-studio journal [--home <dir>] [--lane command|digest] [--state <状态>] [--verify] [--limit 30]
                                 查询投递审计 WAL（SHA-256 哈希链）并核验防篡改完整性
  persona-lark-studio alert --title <标题> [--severity P0] [--urgency app|sms|phone] [--scope <范围>] [--push]
                                 发送只读 P0 异常告警（支持 phone→sms→app 加急降级 DING）
  persona-lark-studio diff-tier [--repo .] [--base <ref>] [--head <ref>]
                                 零 LLM 成本 S/M/L 确定性 Diff 风险分层门禁
  persona-lark-studio disk-gc [--home <dir>] [--days 14] [--apply]
                                 保守型磁盘 GC 与空间水位检查（默认 dry-run）
  persona-lark-studio kb-search --query <关键词> [--dirs dir1,dir2] [--top 8]
                                 零依赖中文双字 + 英文标识符本地 Markdown 知识检索
  persona-lark-studio kb-sync [--home <dir>] [--source-id <id>] [--profile <p>] [--dry-run]
                                 增量同步已配置的 Lark 云文档知识库（Wiki/Docx/文件夹）并脱敏建本地索引
  persona-lark-studio kb-status [--home <dir>]
                                 查看云端知识库同步配置与缓存文档数
  persona-lark-studio kb-query --query <关键词> [--scope all|team|local] [--role main] [--top-k 6]
                                 跨云端团队知识库与本地索引按角色授权检索（附带原文链接与过期提醒）
  persona-lark-studio team-collab <status|init-base|feed|check-conflict|claim-work|post-pitfall|post-release> [flags]
                                 A2A 团队协同黑板（在改分支锁/踩坑速记/发版通告）与防撞车查询
  persona-lark-studio doctor [--home <dir>] [--json] [--test-card] [--lane command|digest]
                                 运行 8 项端到端健康体检（或加 --test-card 直接发送飞书验收测试卡）
  persona-lark-studio cli-update [--id all|agy|codex|...] [--dry-run]
                                 执行 6-CLI 统一跟随更新（忙时跳过 deferred_busy）
  persona-lark-studio backup [--home <dir>]
                                 执行 Persona PostgreSQL 逻辑快照备份与轮转
  persona-lark-studio service <install|uninstall|stop|status|drain> [--home <dir>] [--json]
                                 管理 macOS launchd / Linux systemd / Windows 无黑窗开机后台服务（Bridge + Studio API）
  persona-lark-studio leak-check [--dir .] [--deny word1,word2]
                                 构建期零泄露硬门禁扫描（命中即以非零状态阻断）
  persona-lark-studio version`)
}

func loadCore(homeFlag string) (*config.Config, *secrets.Vault, *store.Store) {
	studioHome := homeFlag
	if studioHome == "" {
		studioHome = config.DefaultHome()
	}
	studioHome = config.ExpandHome(studioHome)
	cfg, err := config.Load(studioHome)
	if err != nil {
		fatalf("加载配置失败：%v", err)
	}
	vault, err := secrets.New(filepath.Join(studioHome, "secrets"), true)
	if err != nil {
		fatalf("初始化密钥保险箱失败：%v", err)
	}
	st, err := store.Open(filepath.Join(studioHome, "state.json"))
	if err != nil {
		fatalf("打开状态库失败：%v", err)
	}
	return cfg, vault, st
}

func handleNoArgLaunch() {
	if runtime.GOOS != "windows" {
		runStudio(nil)
		return
	}
	// On Windows, double-clicking the .exe should NEVER trap the user in a black console window
	// that kills the daemon when closed. Prefer launching the zero-console native WinForms panel.
	if exe, err := os.Executable(); err == nil && exe != "" {
		dir := filepath.Dir(exe)
		for _, vbsName := range []string{"PersonaLark-Panel.vbs", "LarkStudio-Panel.vbs"} {
			vbs := filepath.Join(dir, vbsName)
			if _, err := os.Stat(vbs); err == nil {
				_ = exec.Command("wscript.exe", "//B", "//NoLogo", vbs).Start()
				return
			}
		}
		for _, ps1Name := range []string{"PersonaLark-Panel.ps1", "LarkStudio-Panel.ps1"} {
			ps1 := filepath.Join(dir, ps1Name)
			if _, err := os.Stat(ps1); err == nil {
				_ = exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-STA", "-File", ps1).Start()
				return
			}
		}
	}
	// Standalone bare .exe fallback: start silent background daemons so closing this window never stops services.
	cfg, _, _ := loadCore("")
	_, _, _ = prompts.EnsurePersonaSteerSkill(cfg.PersonaHome)
	_, _, _ = prompts.EnsurePersonaMainBrainGuard(cfg.PersonaHome)
	binPath, _ := os.Executable()
	ctx := context.Background()
	_, sErr := service.InstallStudio(ctx, binPath, cfg.StudioHome, strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE")))
	_, bErr := service.Install(ctx, binPath, cfg.StudioHome)
	fmt.Printf("Persona Lark %s（Windows 后台模式）\n", Version)
	if sErr == nil && bErr == nil {
		fmt.Println("✓ 已以无黑窗方式启动并注册开机后台服务（本地 API + 飞书桥接）。")
		fmt.Println("  您可以放心关闭本窗口，后台服务将继续在后台稳定运行，不会中断。")
	} else {
		fmt.Printf("! 后台服务注册提示：studio=%v bridge=%v\n", sErr, bErr)
	}
	if !cfg.CommandBot.Enabled || strings.TrimSpace(cfg.CommandBot.AppID) == "" {
		fmt.Println("")
		fmt.Println("尚未检测到飞书机器人配置，正在进入 4 步交互式初始化向导（含 AI 模型配置）...")
		fmt.Println("")
		if err := runInitWithIO(ctx, []string{"--home", cfg.StudioHome}, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "初始化未完成：%v\n", err)
		}
	} else {
		fmt.Println("")
		fmt.Println("常用命令：")
		fmt.Println("  persona-lark.exe service status   查看后台运行状态")
		fmt.Println("  persona-lark.exe setup-model      配置 AI 模型与工作角色")
		fmt.Println("  persona-lark.exe setup-sidebar    探测 Persona 动态地址与 Lark 侧边栏链接")
		fmt.Println("  persona-lark.exe init             重新配置模型与飞书机器人")
		fmt.Println("  persona-lark.exe doctor           运行 8 项健康体检")
	}
	fmt.Print("\n按回车键关闭本窗口（后台服务不受影响）...")
	var dummy string
	_, _ = fmt.Scanln(&dummy)
}

func runStudio(args []string) {
	fs := flag.NewFlagSet("studio", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录（默认 ~/.persona-lark-studio）")
	port := fs.Int("port", 18770, "仅监听 127.0.0.1 的本地 API 端口")
	_ = fs.Bool("no-open", true, "已废弃（保留参数兼容，当前为纯 API 后台模式，不再提供独立网页）")
	presetsDir := fs.String("presets", "", "外部预设模板目录（默认自动探测 templates/）")
	_ = fs.Parse(args)

	cfg, vault, st := loadCore(*home)
	_, _, _ = prompts.EnsurePersonaSteerSkill(cfg.PersonaHome)
	_, _, _ = prompts.EnsurePersonaMainBrainGuard(cfg.PersonaHome)
	binPath, _ := os.Executable()
	pDir := *presetsDir
	if pDir == "" {
		if wd, err := os.Getwd(); err == nil {
			cand := filepath.Join(wd, "templates")
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				pDir = cand
			}
		}
	}

	srv, err := studio.NewServer(Version, cfg, vault, st, binPath, pDir)
	if err != nil {
		fatalf("创建控制中枢失败：%v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	addr, err := srv.ListenAndServe(ctx, *port)
	if err != nil {
		fatalf("监听本地回环端口失败：%v", err)
	}
	fmt.Printf("Persona Lark Studio %s 本地后台 API 服务已启动\n", Version)
	fmt.Printf("本地回环 API 地址：http://%s（纯 API 模式，已启用随机 Session Token 与 Host 校验；请通过 Persona 侧边栏「飞书协同」扩展使用）\n", addr)
	<-ctx.Done()
	fmt.Println("本地后台 API 服务已优雅关闭。")
}

func runBridge(args []string) {
	fs := flag.NewFlagSet("bridge", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	_ = fs.Parse(args)

	cfg, vault, st := loadCore(*home)
	_, _, _ = prompts.EnsurePersonaSteerSkill(cfg.PersonaHome)
	_, _, _ = prompts.EnsurePersonaMainBrainGuard(cfg.PersonaHome)
	execCfg := cfg.EffectiveExecution()
	var pc *persona.Client
	if execCfg.Mode != "standalone" {
		c, err := persona.NewFromConfig(cfg)
		if err != nil {
			if execCfg.Mode == "persona" {
				fatalf("连接 Persona 配置失败：%v", err)
			}
			fmt.Fprintf(os.Stderr, "[bridge] 未检测到 Persona Hub（%v），自动切换独立轻量引擎模式启动\n", redact.Text(err.Error()))
		} else {
			pc = c
		}
	}
	cleanupPID, err := service.WritePID(cfg.StudioHome)
	if err != nil {
		fatalf("写入 bridge.pid 失败：%v", err)
	}
	defer cleanupPID()

	var cmdBot bridge.Messenger
	if cfg.CommandBot.Enabled {
		cmdBot = lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
	}
	var digBot bridge.Messenger
	if cfg.DigestBot.Enabled {
		digBot = lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
	}
	var personaAPI bridge.PersonaAPI
	if pc != nil {
		personaAPI = pc
	}
	eng := bridge.NewEngine(cfg, st, personaAPI, cmdBot, digBot)
	eng.SetStandaloneRunner(standalone.NewWithPools(cfg.StudioHome, cfg.EffectiveAccountPools(), vault))
	// Wrap digBot with WriteGate + LeaderEpoch fencing for scheduler, triage, and quota alerts too.
	digBot = bridge.NewGuardedMessenger(digBot, st, eng.LeaderEpoch)

	streamCtx, cancelStreams := context.WithCancel(context.Background())
	defer cancelStreams()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	// Built-in background scheduler: daily morning triage, evening/weekly digests, PG backup, 6-CLI busy-aware updates.
	morningJob := func(ctx context.Context) error {
		items := collectUnreadItems(ctx, cfg)
		if len(items) == 0 {
			return nil
		}
		var verifier triage.BatchVerifier
		if pc != nil {
			verifier = triage.NewPersonaBatchVerifier(pc, cfg, time.Second)
		}
		_, err := triage.NewRunner(cfg, st, digBot, verifier).Run(ctx, items, true)
		return err
	}

	// Wire Lark shortcut commands (/todo, /triage, /inbox) cleanly into Bridge engine.
	todoProfile := strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE"))
	if todoProfile == "" {
		todoProfile = cfg.CommandBot.Profile
	}
	todoCLI := lark.NewCLIClient(cfg.LarkBin, todoProfile)
	var (
		leaderMu     sync.Mutex
		leaderCancel context.CancelFunc
		coalescer    *bridge.InboundCoalescer
		bridgeInbox  *inbox.Monitor
	)
	getBridgeInbox := func() *inbox.Monitor {
		leaderMu.Lock()
		defer leaderMu.Unlock()
		return bridgeInbox
	}
	studioIPC := studio.NewLocalRuntimeClient(cfg.StudioHome)
	eng.SetShortcuts(bridge.ShortcutDeps{
		ListTodos: func(ctx context.Context) ([]cards.TodoCardItem, string) {
			if bi := getBridgeInbox(); bi != nil {
				items, note := bi.ListOpenTodos(ctx)
				out := make([]cards.TodoCardItem, 0, len(items))
				for _, it := range items {
					out = append(out, cards.TodoCardItem{ID: it.ID, Summary: it.Summary, Source: it.Source, Due: it.Due})
				}
				return out, note
			}
			if items, note, ok := studioIPC.ListTodos(ctx); ok {
				return items, note
			}
			larkItems, err := todoCLI.ListMyTasks(ctx, 20)
			if err != nil {
				if lark.IsMissingScopeError(err) {
					return nil, "提示：飞书任务尚未授权 `task:task:read`。"
				}
				return nil, "读取飞书任务失败，请检查 lark-cli 登录态。"
			}
			out := make([]cards.TodoCardItem, 0, len(larkItems))
			for _, it := range larkItems {
				out = append(out, cards.TodoCardItem{ID: it.ID, Summary: it.Summary, Source: "lark", Due: it.Due})
			}
			return out, ""
		},
		CompleteTodo: func(ctx context.Context, id, source string) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.CompleteTodo(ctx, id, source)
			}
			if handled, err := studioIPC.CompleteTodo(ctx, id, source); handled {
				return err
			}
			return todoCLI.CompleteTask(ctx, id)
		},
		InboxStatus: func(ctx context.Context) (bridge.InboxSnapshotView, bool) {
			if bi := getBridgeInbox(); bi != nil {
				s := bi.StatusSummary()
				return bridge.InboxSnapshotView{
					Paused:            s.Paused,
					Pending:           s.Pending,
					Snoozed:           s.Snoozed,
					DebounceSec:       s.Learning.DebounceSec,
					Coalesced:         s.Learning.CoalescedSaved,
					Samples:           s.Learning.ExamplesCount,
					AdoptionPct:       s.Learning.AdoptionRatePct,
					GroupAtMe:         s.GroupAtMe,
					GroupSkipAtAll:    s.GroupSkipAtAll,
					GroupFocusMode:    s.GroupFocusMode,
					GroupAckMode:      s.GroupAckMode,
					FocusChatsCount:   s.FocusChatsCount,
					AutoReply:         s.AutoReply,
					AutoReplyNotice:   s.AutoReplyNotice,
					AlwaysReviewCount: s.AlwaysReviewCount,
					VipWatchEnabled:   s.VipWatchEnabled,
					VipWatchCount:     s.VipWatchCount,
					VipUrgentAfterMin: s.VipUrgentAfterMin,
					VipFoldedCount:    s.VipFoldedCount,
				}, true
			}
			if v, ok := studioIPC.InboxStatus(ctx); ok {
				return bridge.InboxSnapshotView{
					Paused:            v.Paused,
					Pending:           v.Pending,
					Snoozed:           v.Snoozed,
					DebounceSec:       v.DebounceSec,
					Coalesced:         v.Coalesced,
					Samples:           v.Samples,
					AdoptionPct:       v.AdoptionPct,
					GroupAtMe:         v.GroupAtMe,
					GroupSkipAtAll:    v.GroupSkipAtAll,
					GroupFocusMode:    v.GroupFocusMode,
					GroupAckMode:      v.GroupAckMode,
					FocusChatsCount:   v.FocusChatsCount,
					AutoReply:         v.AutoReply,
					AutoReplyNotice:   v.AutoReplyNotice,
					AlwaysReviewCount: v.AlwaysReviewCount,
					VipWatchEnabled:   v.VipWatchEnabled,
					VipWatchCount:     v.VipWatchCount,
					VipUrgentAfterMin: v.VipUrgentAfterMin,
					VipFoldedCount:    v.VipFoldedCount,
				}, true
			}
			return bridge.InboxSnapshotView{}, false
		},
		SetInboxPause: func(ctx context.Context, paused bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetPaused(paused)
			}
			return studioIPC.SetInboxPause(ctx, paused)
		},
		SetInboxGroup: func(ctx context.Context, enabled bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetGroupAtMe(enabled)
			}
			return studioIPC.SetInboxGroup(ctx, enabled)
		},
		SetInboxAuto: func(ctx context.Context, enabled bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetAutoReply(enabled)
			}
			return studioIPC.SetInboxAuto(ctx, enabled)
		},
		SetInboxGroupAck: func(ctx context.Context, mode string) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetGroupAckMode(mode)
			}
			return studioIPC.SetInboxGroupAckMode(ctx, mode)
		},
		SetInboxVip: func(ctx context.Context, enabled bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetVipWatchEnabled(enabled)
			}
			return studioIPC.SetInboxVip(ctx, enabled)
		},
		TriggerTriage: func(ctx context.Context) error {
			items := collectUnreadItems(ctx, cfg)
			if len(items) == 0 {
				if digBot != nil && strings.TrimSpace(cfg.OwnerChatID) != "" {
					_, _ = digBot.SendText(ctx, cfg.OwnerChatID, "近 16 小时内暂无未回复的私聊或群聊 @我 消息，无需处理。")
				}
				return nil
			}
			var verifier triage.BatchVerifier
			if pc != nil {
				verifier = triage.NewPersonaBatchVerifier(pc, cfg, time.Second)
			}
			_, err := triage.NewRunner(cfg, st, digBot, verifier).Run(ctx, items, true)
			return err
		},
		OnTaskStart: func(ctx context.Context, title, prompt, role string, readOnly bool) string {
			if readOnly {
				return ""
			}
			liveCfg := cfg
			if latest, err := config.Load(cfg.StudioHome); err == nil && latest != nil {
				liveCfg = latest
			}
			yx := liveCfg.EffectiveDigest().Yunxiao
			if !yx.Enabled || !yx.EffectiveAutoMarkReqInProgress() || strings.TrimSpace(yx.OrgID) == "" {
				return ""
			}
			tok, err := vault.Get(yx.TokenKey)
			if err != nil || strings.TrimSpace(tok) == "" {
				return ""
			}
			serials := digest.ExtractWorkitemSerials(title, prompt)
			if len(serials) == 0 {
				return ""
			}
			ycfg := digest.YunxiaoConfig{
				APIBase:    yx.APIBase,
				OrgID:      yx.OrgID,
				AssigneeID: yx.AssigneeID,
				Token:      tok,
				Timeout:    8 * time.Second,
			}
			var updated []string
			for _, sn := range serials {
				kvKey := "yx_req_inprog:" + sn
				if st.GetKV(kvKey) != "" {
					continue
				}
				tr, err := digest.MarkReqInProgress(ctx, ycfg, sn)
				if err != nil {
					continue
				}
				if tr.Updated {
					_ = st.SetKV(kvKey, tr.ToStatus)
					updated = append(updated, fmt.Sprintf("%s（%s→%s）", tr.Serial, tr.FromStatus, tr.ToStatus))
				} else if tr.Reason == "already_started_or_later" || tr.Reason == "not_req" {
					_ = st.SetKV(kvKey, tr.Reason)
				}
			}
			if len(updated) == 0 {
				return ""
			}
			return "已自动更新云效需求单进入中间态：" + strings.Join(updated, "、")
		},
	})

	digestDeps := scheduler.DigestDeps{
		Vault:   vault,
		Persona: pc,
		InboxSummary: func(ctx context.Context) *digest.InboxDigestSummary {
			if bi := getBridgeInbox(); bi != nil {
				s := bi.StatusSummary()
				todos, _ := bi.ListOpenTodos(ctx)
				var titles []string
				for i, td := range todos {
					if i >= 5 {
						break
					}
					titles = append(titles, td.Summary)
				}
				return &digest.InboxDigestSummary{
					Enabled: true, Paused: s.Paused, PendingDrafts: s.Pending,
					SnoozedDrafts: s.Snoozed, OpenTodos: len(todos), TopTodoTitles: titles,
				}
			}
			if v, ok := studioIPC.InboxStatus(ctx); ok {
				todos, _, _ := studioIPC.ListTodos(ctx)
				var titles []string
				for i, td := range todos {
					if i >= 5 {
						break
					}
					titles = append(titles, td.Summary)
				}
				return &digest.InboxDigestSummary{
					Enabled: true, Paused: v.Paused, PendingDrafts: v.Pending,
					SnoozedDrafts: v.Snoozed, OpenTodos: len(todos), TopTodoTitles: titles,
				}
			}
			return nil
		},
		SystemHealth: func(ctx context.Context) *digest.SystemDigestHealth {
			var usage persona.UsageSummary
			if pc != nil {
				usage = pc.GetUsage(ctx, cfg.PersonaHome)
			}
			fo := models.LoadFailoverState(st)
			rem, prov := models.PrimaryRemainingQuota(cfg, fo, usage)
			multiSnap := accountpool.Open(cfg.StudioHome, cfg.EffectiveAccountPools()).SnapshotAll(time.Now().UTC())
			codexSnap := multiSnap.Providers["codex"]
			dwell := ""
			if fo.DwellUntil != nil {
				dwell = fo.DwellUntil.Format(time.RFC3339)
			}
			return &digest.SystemDigestHealth{
				RoutingMode:        cfg.Models.Mode,
				RemainingQuotaPct:  rem,
				QuotaWindowLabel:   prov,
				FailoverActive:     fo.Active,
				FailoverDwellUntil: dwell,
				CodexPoolHealthy:   codexSnap.Healthy,
				CodexPoolTotal:     codexSnap.Total,
				AccountPoolSummary: accountpool.FormatSummary(multiSnap),
			}
		},
	}

	sched := scheduler.New(cfg, st, scheduler.DefaultHandlersWithDeps(cfg, st, digBot, morningJob, digestDeps))

	// Strict Leader/Standby lifecycle isolation:
	// Standby instances NEVER run ReconcileOnStartup, inbound streams, queue dispatch, scheduler, archive, or quota mutations.
	startLeaderRuntime := func(epoch int64) {
		leaderMu.Lock()
		if leaderCancel != nil {
			eng.SetLeaderEpoch(epoch)
			leaderMu.Unlock()
			return
		}
		lCtx, lCancel := context.WithCancel(streamCtx)
		leaderCancel = lCancel
		eng.SetLeaderEpoch(epoch)

		var localCoalescer *bridge.InboundCoalescer
		if cfg.CommandBot.Enabled {
			resolvedLark := config.ResolveBinary(cfg.LarkBin)
			debounceWin := cfg.EffectiveInboundDebounce()
			localCoalescer = bridge.NewInboundCoalescer(eng, debounceWin, func(tid string, batch []bridge.InboundMessage, err error) {
				if err != nil {
					mid := ""
					if len(batch) > 0 {
						mid = batch[0].MessageID
					}
					fmt.Fprintf(os.Stderr, "[bridge] inbound batch (%d msg, first=%s) rejected: %v\n", len(batch), mid, err)
					return
				}
				if tid != "" && len(batch) > 0 {
					first := batch[0]
					if len(batch) > 1 {
						fmt.Fprintf(os.Stderr, "[bridge] dispatched coalesced task %s for %d messages (first=%s last=%s type=%s)\n", tid, len(batch), first.MessageID, batch[len(batch)-1].MessageID, first.MsgType)
					} else {
						fmt.Fprintf(os.Stderr, "[bridge] dispatched task %s for message %s (type=%s reply_to=%s)\n", tid, first.MessageID, first.MsgType, first.ReplyToMessageID)
					}
				}
			})
			coalescer = localCoalescer
			eng.SetPendingInboundChecker(localCoalescer.IsPending)
			msgStream := &lark.EventStream{Bin: resolvedLark, Profile: cfg.CommandBot.Profile, EventKey: "im.message.receive_v1"}
			go func() {
				_ = msgStream.Run(lCtx, func(ev map[string]any) {
					im, ok := parseInboundMessage(ev)
					if !ok {
						fmt.Fprintf(os.Stderr, "[bridge] skipped unrecognized inbound event keys=%d\n", len(ev))
						return
					}
					if tid, buffered, err := localCoalescer.Submit(lCtx, im); err != nil {
						fmt.Fprintf(os.Stderr, "[bridge] inbound message %s rejected: %v\n", im.MessageID, err)
					} else if !buffered && tid != "" {
						fmt.Fprintf(os.Stderr, "[bridge] dispatched task %s for message %s (type=%s reply_to=%s)\n", tid, im.MessageID, im.MsgType, im.ReplyToMessageID)
					}
				})
			}()
			cardStream := &lark.EventStream{Bin: resolvedLark, Profile: cfg.CommandBot.Profile, EventKey: "card.action.trigger"}
			go func() {
				_ = cardStream.Run(lCtx, func(ev map[string]any) {
					if act, ok := parseCardAction(ev); ok {
						eng.DispatchCardActionAsync(lCtx, act, func(err error) {
							fmt.Fprintf(os.Stderr, "[bridge] card action %s rejected: %v\n", act.Kind, err)
						})
					}
				})
			}()
			go eng.StartCatchupLoop(lCtx)
		}
		if p := strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE")); p != "" {
			if mon, mErr := inbox.Open(lCtx, cfg.StudioHome, p); mErr == nil {
				bridgeInbox = mon
				go mon.Run(lCtx)
			}
		}
		leaderMu.Unlock()

		// Only the active Leader reconciles stale tasks/outbox from a prior crashed Leader.
		if n := eng.ReconcileOnStartup(lCtx); n > 0 {
			fmt.Fprintf(os.Stderr, "[bridge] reconciled %d stale task(s) left from prior run\n", n)
		}
		go eng.StartOutboxWorker(lCtx, 5*time.Second)
		go eng.StartQueueDispatcher(lCtx, 1*time.Second)
		go eng.StartProgressMonitor(lCtx, 30*time.Second)
		go sched.Run(lCtx)

		// Background QuotaGuard + Persona launcher reconciler loop (leader-only).
		go func() {
			notifyQuota := func(title, body string) {
				if digBot == nil || strings.TrimSpace(cfg.OwnerChatID) == "" {
					return
				}
				card := cards.IncidentAlertCard(title, "多模型配额自动守护", body)
				idem := fmt.Sprintf("quota-guard:%s:%d", title, time.Now().UTC().Unix()/300)
				_, _ = bridge.ReliableSendFenced(lCtx, st, digBot, "digest", idem, "send_card", cfg.OwnerChatID, false, card, "", eng.LeaderEpoch())
			}
			userHome, _ := os.UserHomeDir()
			runCycle := func() {
				if eng.LeaderEpoch() == store.StandbyEpoch {
					return
				}
				now := time.Now().UTC()
				liveCfg := cfg.Clone()
				if latestCfg, loadErr := config.Load(cfg.StudioHome); loadErr == nil && latestCfg != nil {
					liveCfg = latestCfg
				}
				models.RunQuotaGuard(lCtx, liveCfg, st, pc, notifyQuota, now)
				if pc != nil && eng.LeaderEpoch() != store.StandbyEpoch {
					models.RunPersonaLauncherReconciler(lCtx, liveCfg, st, pc, userHome, notifyQuota, now)
				}
			}

			select {
			case <-lCtx.Done():
				return
			case <-time.After(3 * time.Second):
				runCycle()
			}

			ticker := time.NewTicker(2 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-lCtx.Done():
					return
				case <-ticker.C:
					runCycle()
				}
			}
		}()

		// Background incremental group chat archive loop (leader-only).
		if acfg := cfg.EffectiveArchive(); acfg.Enabled && cfg.CommandBot.Enabled && len(cfg.Triage.WatchChatIDs) > 0 {
			go func() {
				arch := archive.Open(cfg.StudioHome)
				cli := lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
				interval := time.Duration(acfg.IntervalMin) * time.Minute
				if interval < time.Minute {
					interval = 10 * time.Minute
				}
				syncOnce := func() {
					rep := arch.SyncAll(lCtx, cli, cfg.Triage.WatchChatIDs, 24*time.Hour)
					if rep.TotalAdded > 0 || rep.TotalRevised > 0 {
						_ = st.AddAudit("archive_sync", fmt.Sprintf("增量归档 %d 个群：新增 %d 条，修订 %d 条", rep.ChatsSynced, rep.TotalAdded, rep.TotalRevised))
					}
				}
				syncOnce()
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-lCtx.Done():
						return
					case <-ticker.C:
						syncOnce()
					}
				}
			}()
		}
	}

	stopLeaderRuntime := func() {
		leaderMu.Lock()
		eng.SetLeaderEpoch(store.StandbyEpoch)
		c := leaderCancel
		leaderCancel = nil
		coalescer = nil
		bridgeInbox = nil
		leaderMu.Unlock()
		if c != nil {
			c()
		}
	}

	// Single-writer leader lease with epoch fencing (fail-closed standby until lease is won).
	eng.SetLeaderEpoch(store.StandbyEpoch)
	hostName, _ := os.Hostname()
	if strings.TrimSpace(hostName) == "" {
		hostName = "local"
	}
	leaderOwnerID := fmt.Sprintf("%s:%d:%d", hostName, os.Getpid(), time.Now().UTC().UnixNano())
	if lease, won, lErr := st.AcquireOrRenewLease(leaderOwnerID, os.Getpid(), 45*time.Second, time.Now().UTC()); lErr == nil {
		if won {
			fmt.Fprintf(os.Stderr, "[bridge] acquired leader lease epoch=%d owner=%s\n", lease.Epoch, leaderOwnerID)
			startLeaderRuntime(lease.Epoch)
		} else {
			fmt.Fprintf(os.Stderr, "[bridge] standby mode: active leader is %s (epoch=%d), all workers paused until lease expires\n", lease.OwnerID, lease.Epoch)
		}
	} else {
		fmt.Fprintf(os.Stderr, "[bridge] standby mode: failed initial lease acquire (%v), will retry in 15s\n", lErr)
	}
	defer func() {
		stopLeaderRuntime()
		_ = st.ReleaseLease(leaderOwnerID)
	}()
	go func() {
		tk := time.NewTicker(15 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-tk.C:
				lease, won, lErr := st.AcquireOrRenewLease(leaderOwnerID, os.Getpid(), 45*time.Second, time.Now().UTC())
				if lErr != nil {
					continue
				}
				if won {
					if eng.LeaderEpoch() != lease.Epoch {
						fmt.Fprintf(os.Stderr, "[bridge] promoted/renewed leader lease epoch=%d\n", lease.Epoch)
					}
					startLeaderRuntime(lease.Epoch)
				} else if eng.LeaderEpoch() != store.StandbyEpoch {
					fmt.Fprintf(os.Stderr, "[bridge] lost leader lease to %s (epoch=%d), demoting to standby\n", lease.OwnerID, lease.Epoch)
					stopLeaderRuntime()
				}
			}
		}
	}()

	// Cross-platform drain marker watcher (enables graceful --drain on Windows without SIGHUP).
	drainFile := service.DrainMarkerPath(cfg.StudioHome)
	_ = os.Remove(drainFile)
	drainTrigger := make(chan struct{}, 1)
	go func() {
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-tk.C:
				if _, err := os.Stat(drainFile); err == nil {
					_ = os.Remove(drainFile)
					select {
					case drainTrigger <- struct{}{}:
					default:
					}
					return
				}
			}
		}
	}()

	_ = st.AddAudit("bridge_start", fmt.Sprintf("双 Bot 桥接引擎与内置定时调度已启动（PID %d · mode=%s）", os.Getpid(), execCfg.Mode))
	fmt.Printf("Persona Lark Studio Bridge %s 运行中（PID %d · mode=%s），等待飞书长连接事件…\n", Version, os.Getpid(), execCfg.Mode)

	select {
	case sig := <-sigCh:
		fmt.Printf("收到信号 %s，开始执行 --drain 优雅排空…\n", sig)
	case <-drainTrigger:
		fmt.Println("收到跨平台排空标记（bridge.drain），开始执行 --drain 优雅排空…")
	}
	cancelStreams()
	leaderMu.Lock()
	activeCoalescer := coalescer
	leaderMu.Unlock()
	if activeCoalescer != nil {
		activeCoalescer.FlushAll(context.Background())
	}
	if err := eng.Drain(time.Duration(cfg.DrainTimeoutS) * time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "排空提示：%v\n", err)
	}
	fmt.Println("桥接引擎已安全退出。")
}

func collectUnreadItems(ctx context.Context, cfg *config.Config) []triage.RawInboxItem {
	var items []triage.RawInboxItem
	seen := map[string]bool{}
	appendUnique := func(it triage.RawInboxItem, dedupKey string) {
		if dedupKey != "" {
			if seen[dedupKey] {
				return
			}
			seen[dedupKey] = true
		}
		items = append(items, it)
	}

	// 1. Personal unreplied group @me and P2P messages (covers all non-muted groups, even outside FocusChats).
	for _, it := range collectPersonalUnreadAtMe(ctx, cfg) {
		appendUnique(it, it.Source+":"+it.ChatID+":"+it.Title+":"+it.Body)
	}

	// 2. Explicitly watched group archives (if WatchChatIDs are configured).
	if cfg.CommandBot.Enabled && len(cfg.Triage.WatchChatIDs) > 0 {
		cli := lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
		if cfg.EffectiveArchive().Enabled {
			arch := archive.Open(cfg.StudioHome)
			rep := arch.SyncAll(ctx, cli, cfg.Triage.WatchChatIDs, 24*time.Hour)
			added := 0
			for _, r := range rep.Results {
				for _, m := range r.NewOrRevised {
					if m.Deleted || strings.TrimSpace(m.Body) == "" {
						continue
					}
					title := "群聊增量消息"
					if len(m.Revisions) > 0 {
						title = "群聊已修订消息"
					}
					appendUnique(triage.RawInboxItem{
						Source: "group",
						ChatID: m.ChatID,
						Title:  title,
						Body:   m.Body,
					}, "arch:"+m.ChatID+":"+m.MessageID)
					added++
				}
			}
			if added == 0 {
				for _, m := range arch.RecentMessages(cfg.Triage.WatchChatIDs, time.Now().Add(-16*time.Hour), 40) {
					appendUnique(triage.RawInboxItem{
						Source: "group",
						ChatID: m.ChatID,
						Title:  "群聊归档消息",
						Body:   m.Body,
					}, "arch:"+m.ChatID+":"+m.MessageID)
				}
			}
			return items
		}
		since := time.Now().Add(-16 * time.Hour)
		for _, cid := range cfg.Triage.WatchChatIDs {
			msgs, err := cli.ListChatMessages(ctx, cid, since)
			if err != nil {
				continue
			}
			for _, m := range msgs {
				body, _ := m["content"].(string)
				if body == "" {
					body, _ = m["text"].(string)
				}
				appendUnique(triage.RawInboxItem{
					Source: "group",
					ChatID: cid,
					Title:  "会话未读消息",
					Body:   body,
				}, "")
			}
		}
	}
	return items
}

// collectPersonalUnreadAtMe scans the owner's last 16h of group @me and P2P messages,
// filtering out @all broadcasts, muted chats/senders, and items the owner already replied to.
func collectPersonalUnreadAtMe(ctx context.Context, cfg *config.Config) []triage.RawInboxItem {
	var prefs struct {
		Profile            string            `json:"Profile"`
		GroupSkipAtAll     *bool             `json:"GroupSkipAtAll"`
		MutedChats         map[string]string `json:"MutedChats"`
		MutedSenders       map[string]string `json:"MutedSenders"`
		VipWatchEnabled    bool              `json:"VipWatchEnabled"`
		VipWatchSenders    map[string]string `json:"VipWatchSenders"`
		VipWatchMutedChats map[string]string `json:"VipWatchMutedChats"`
	}
	if cfg != nil && strings.TrimSpace(cfg.StudioHome) != "" {
		if raw, err := os.ReadFile(filepath.Join(cfg.StudioHome, "inbox.json")); err == nil {
			_ = json.Unmarshal(raw, &prefs)
		}
	}
	profile := strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE"))
	if profile == "" {
		profile = strings.TrimSpace(prefs.Profile)
	}
	if profile == "" && cfg != nil {
		profile = strings.TrimSpace(cfg.EffectiveKnowledgeSync().Profile)
	}
	if profile == "" && cfg != nil {
		profile = strings.TrimSpace(cfg.EffectiveTeamCollab().Profile)
	}
	if profile == "" {
		return nil
	}
	skipAtAll := true
	if prefs.GroupSkipAtAll != nil {
		skipAtAll = *prefs.GroupSkipAtAll
	}
	larkBin := ""
	if cfg != nil {
		larkBin = cfg.LarkBin
	}
	cli := lark.NewCLIClient(larkBin, profile)
	tCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	ownerID, err := cli.User(tCtx)
	if err != nil || ownerID == "" {
		return nil
	}
	now := time.Now().Truncate(time.Second)
	since := now.Add(-16 * time.Hour)

	var rawMsgs []lark.PrivateMessage
	if gmsgs, gerr := cli.SearchGroupAtMe(tCtx, since, now); gerr == nil {
		rawMsgs = append(rawMsgs, gmsgs...)
	}
	if prefs.VipWatchEnabled && len(prefs.VipWatchSenders) > 0 {
		var vipIDs []string
		for k := range prefs.VipWatchSenders {
			if strings.HasPrefix(strings.TrimSpace(k), "ou_") {
				vipIDs = append(vipIDs, strings.TrimSpace(k))
			}
		}
		if len(vipIDs) > 0 {
			if vmsgs, verr := cli.SearchGroupBySenders(tCtx, vipIDs, since, now); verr == nil {
				for _, vm := range vmsgs {
					if _, muted := prefs.VipWatchMutedChats[vm.Chat]; !muted {
						rawMsgs = append(rawMsgs, vm)
					}
				}
			}
		}
	}
	if pmsgs, perr := cli.SearchPrivate(tCtx, since, now); perr == nil {
		rawMsgs = append(rawMsgs, pmsgs...)
	}
	if len(rawMsgs) == 0 {
		return nil
	}

	// Keep the latest incoming candidate per (chat, sender) and verify via RecentFor whether owner already replied.
	type cand struct {
		msg lark.PrivateMessage
	}
	byChat := map[string][]cand{}
	var chatOrder []string
	seenMsg := map[string]bool{}
	for _, m := range rawMsgs {
		if m.Deleted || m.Sender.Type != "user" || m.Sender.Agent || m.Sender.ID == ownerID || strings.TrimSpace(m.Content) == "" {
			continue
		}
		isVip := prefs.VipWatchEnabled && m.Type == "group" && prefs.VipWatchSenders[m.Sender.ID] != ""
		if isVip {
			if _, muted := prefs.VipWatchMutedChats[m.Chat]; muted {
				continue
			}
		} else {
			if m.Type == "group" && skipAtAll && m.IsAtAll(ownerID) {
				continue
			}
			if _, muted := prefs.MutedChats[m.Chat]; muted {
				continue
			}
			if _, muted := prefs.MutedSenders[m.Sender.ID]; muted {
				continue
			}
		}
		if seenMsg[m.ID] {
			continue
		}
		seenMsg[m.ID] = true
		if _, ok := byChat[m.Chat]; !ok {
			chatOrder = append(chatOrder, m.Chat)
		}
		byChat[m.Chat] = append(byChat[m.Chat], cand{msg: m})
	}

	var out []triage.RawInboxItem
	checkedChats := 0
	for _, cid := range chatOrder {
		if checkedChats >= 18 || len(out) >= 25 {
			break
		}
		checkedChats++
		cands := byChat[cid]
		if len(cands) == 0 {
			continue
		}
		ct := cands[0].msg.Type
		recent, rErr := cli.RecentFor(tCtx, cid, ct)
		// Determine which message IDs appear BEFORE any owner reply in recent (descending order).
		unreplied := map[string]bool{}
		if rErr == nil && len(recent) > 0 {
			for _, rm := range recent {
				if rm.Sender.ID == ownerID {
					break
				}
				unreplied[rm.ID] = true
			}
		}
		for _, c := range cands {
			if rErr == nil && len(recent) > 0 && !unreplied[c.msg.ID] {
				continue // owner already replied newer than this message
			}
			sender := strings.TrimSpace(c.msg.Sender.Name)
			if sender == "" {
				sender = c.msg.Sender.ID
			}
			src := "dm"
			title := "[私聊] " + sender
			hint := "近16h未回复私聊"
			if c.msg.Type == "group" {
				src = "group"
				if strings.TrimSpace(c.msg.ChatName) != "" {
					title = fmt.Sprintf("[群·%s] %s", c.msg.ChatName, sender)
				} else {
					title = "[群聊@我] " + sender
				}
				hint = "近16h未回复群聊@我"
			}
			out = append(out, triage.RawInboxItem{
				Source:       src,
				ChatID:       cid,
				Title:        title,
				Body:         redact.Text(c.msg.Content),
				EvidenceHint: hint,
			})
			if len(out) >= 25 {
				break
			}
		}
	}
	return out
}

func runDigest(args []string) {
	fs := flag.NewFlagSet("digest", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	slot := fs.String("slot", "morning", "早晚报时段（morning | evening | weekly）")
	preview := fs.Bool("preview", true, "仅生成预览 JSON，不发送飞书")
	push := fs.Bool("push", false, "经只读日报 Bot 发送并回读核验")
	_ = fs.Parse(args)

	cfg, vault, st := loadCore(*home)
	pc, _ := persona.NewFromConfig(cfg)
	deps := scheduler.DigestDeps{Vault: vault, Persona: pc}
	title, window := "每日早报", 24*time.Hour
	switch strings.ToLower(strings.TrimSpace(*slot)) {
	case "evening":
		title = "每日晚报"
	case "weekly":
		title, window = "每周工作周报", 7*24*time.Hour
	default:
		*slot = "morning"
	}
	if *push {
		if !cfg.DigestBot.Enabled {
			fatalf("只读日报 Bot 未启用")
		}
		digBot := lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
		if err := scheduler.PushUnifiedDigest(context.Background(), cfg, st, digBot, deps, *slot, title, window, time.Now()); err != nil {
			fatalf("四合一早晚报发送失败：%s", redact.Text(err.Error()))
		}
		fmt.Printf("已通过只读日报 Bot 投递 %s\n", title)
		return
	}
	_ = preview
	res := scheduler.BuildUnifiedDigest(context.Background(), cfg, st, deps, *slot, title, window, time.Now())
	printJSON(res)
}

func runAccountPool(args []string) {
	fs := flag.NewFlagSet("account-pool", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	provider := fs.String("provider", "all", "模型类型（all | codex | claude | gemini | glm）")
	resetID := fs.String("reset", "", "重置冷却的账号 ID（或 all）")
	strategy := fs.String("strategy", "", "设置调度策略（priority | round_robin）")
	addFlag := fs.Bool("add", false, "新增或更新一个账号节点")
	removeID := fs.String("remove", "", "移除指定配置账号 ID")
	accID := fs.String("id", "", "账号 ID（可选，自动生成）")
	label := fs.String("label", "", "账号备注名")
	dir := fs.String("dir", "", "隔离账号目录（CODEX_HOME / CLAUDE_CONFIG_DIR / AGY HOME）")
	settingsFile := fs.String("settings", "", "配置文件路径（如 GLM/Claude settings.json）")
	apiKeyEnv := fs.String("api-key-env", "", "从指定环境变量读取 API Key 写入加密保险箱（避免命令行明文留痕）")
	baseURL := fs.String("base-url", "", "可选 API Base URL")
	model := fs.String("model", "", "可选模型覆盖")
	launcher := fs.String("launcher", "", "可选 Persona Launcher 名称（如 agy@backup1 / codex-2 / glm-2）")
	priority := fs.Int("priority", 10, "优先级（越小越优先）")
	_ = fs.Parse(args)

	cfg, vault, _ := loadCore(*home)
	normProv := config.NormalizePoolProvider(*provider)

	if strings.TrimSpace(*strategy) != "" {
		strat := strings.ToLower(strings.TrimSpace(*strategy))
		if strat != accountpool.StrategyPriority && strat != accountpool.StrategyRoundRobin {
			fatalf("无效策略 %q，仅支持 priority 或 round_robin", *strategy)
		}
		targets := accountpool.AllProviders
		if normProv != "" {
			targets = []string{normProv}
		}
		for _, tp := range targets {
			pcfg := cfg.EffectiveProviderPool(tp)
			pcfg.Strategy = strat
			cfg.SetProviderPool(tp, pcfg)
		}
		if _, err := config.Save(cfg); err != nil {
			fatalf("保存策略失败：%v", err)
		}
	}

	if *addFlag {
		if normProv == "" {
			fatalf("添加账号时必须指定 --provider（codex | claude | gemini | glm）")
		}
		apiKey := ""
		if envName := strings.TrimSpace(*apiKeyEnv); envName != "" {
			apiKey = strings.TrimSpace(os.Getenv(envName))
			if apiKey == "" {
				fatalf("环境变量 %s 为空，未读取到 API Key", envName)
			}
		}
		if strings.TrimSpace(*dir) == "" && strings.TrimSpace(*settingsFile) == "" && apiKey == "" && strings.TrimSpace(*launcher) == "" {
			fatalf("请至少提供 --dir、--settings、--api-key-env 或 --launcher 之一")
		}
		pcfg := cfg.EffectiveProviderPool(normProv)
		id := accountpool.SanitizeAccountID(*accID)
		if strings.TrimSpace(*accID) == "" {
			id = fmt.Sprintf("%s-%d", normProv, len(pcfg.Accounts)+1)
		}
		lbl := strings.TrimSpace(*label)
		if lbl == "" {
			lbl = fmt.Sprintf("%s · %s", accountpool.ProviderDisplayName(normProv), id)
		}
		secretKey := ""
		if apiKey != "" {
			secretKey = fmt.Sprintf("pool_%s_%s_key", normProv, id)
			if err := vault.Set(secretKey, apiKey); err != nil {
				fatalf("写入加密保险箱失败：%v", err)
			}
		}
		entry := config.ProviderAccountConfig{
			ID:           id,
			Label:        lbl,
			Home:         strings.TrimSpace(*dir),
			SettingsFile: strings.TrimSpace(*settingsFile),
			SecretKey:    secretKey,
			BaseURL:      strings.TrimSpace(*baseURL),
			Model:        strings.TrimSpace(*model),
			Launcher:     strings.TrimSpace(*launcher),
			Priority:     *priority,
			Enabled:      true,
		}
		updated := false
		for i := range pcfg.Accounts {
			if pcfg.Accounts[i].ID == id {
				if entry.SecretKey == "" {
					entry.SecretKey = pcfg.Accounts[i].SecretKey
				}
				pcfg.Accounts[i] = entry
				updated = true
				break
			}
		}
		if !updated {
			pcfg.Accounts = append(pcfg.Accounts, entry)
		}
		cfg.SetProviderPool(normProv, pcfg)
		if _, err := config.Save(cfg); err != nil {
			fatalf("保存账号池配置失败：%v", err)
		}
	}

	if strings.TrimSpace(*removeID) != "" {
		if normProv == "" {
			fatalf("移除账号时必须指定 --provider（codex | claude | gemini | glm）")
		}
		target := strings.TrimSpace(*removeID)
		pcfg := cfg.EffectiveProviderPool(normProv)
		var kept []config.ProviderAccountConfig
		for _, a := range pcfg.Accounts {
			if a.ID == target {
				if a.SecretKey != "" {
					_ = vault.Set(a.SecretKey, "")
				}
				continue
			}
			kept = append(kept, a)
		}
		pcfg.Accounts = kept
		cfg.SetProviderPool(normProv, pcfg)
		if _, err := config.Save(cfg); err != nil {
			fatalf("移除账号失败：%v", err)
		}
	}

	pool := accountpool.Open(cfg.StudioHome, cfg.EffectiveAccountPools())
	if strings.TrimSpace(*resetID) != "" {
		resetProv := normProv
		if resetProv == "" {
			resetProv = "all"
		}
		if err := pool.ResetCooldown(resetProv, strings.TrimSpace(*resetID)); err != nil {
			fatalf("重置账号池冷却失败：%v", err)
		}
	}
	now := time.Now().UTC()
	if normProv != "" {
		printJSON(pool.SnapshotProvider(normProv, now))
		return
	}
	printJSON(pool.SnapshotAll(now))
}

func runCodexPool(args []string) {
	fs := flag.NewFlagSet("codex-pool", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	resetID := fs.String("reset", "", "重置冷却的账号 ID（或 all）")
	_ = fs.Parse(args)

	cfg, _, _ := loadCore(*home)
	pool := accountpool.Open(cfg.StudioHome, cfg.EffectiveAccountPools())
	if strings.TrimSpace(*resetID) != "" {
		if err := pool.ResetCooldown("codex", strings.TrimSpace(*resetID)); err != nil {
			fatalf("重置 Codex 账号池失败：%v", err)
		}
	}
	printJSON(pool.SnapshotProvider("codex", time.Now().UTC()))
}

func runArchiveSync(args []string) {
	fs := flag.NewFlagSet("archive-sync", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	lookback := fs.Duration("lookback", 24*time.Hour, "首次归档回溯窗口")
	_ = fs.Parse(args)

	cfg, _, _ := loadCore(*home)
	arch := archive.Open(cfg.StudioHome)
	if !cfg.CommandBot.Enabled || len(cfg.Triage.WatchChatIDs) == 0 {
		printJSON(arch.Stats())
		return
	}
	cli := lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
	rep := arch.SyncAll(context.Background(), cli, cfg.Triage.WatchChatIDs, *lookback)
	printJSON(map[string]any{"report": rep, "stats": arch.Stats()})
}

func runSecondReview(args []string) {
	fs := flag.NewFlagSet("second-review", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	repo := fs.String("repo", ".", "Git 仓库路径")
	base := fs.String("base", "", "基线 ref（留空比较工作区与 HEAD）")
	head := fs.String("head", "", "目标 ref（配合 --base 使用）")
	provider := fs.String("provider", "auto", "审查引擎（auto | codex | agy | claude | codebuddy）")
	force := fs.Bool("force", false, "即使是 S 级小改动也强制执行二审")
	_ = fs.Parse(args)

	cfg, vault, _ := loadCore(*home)
	poolsCfg := cfg.EffectiveAccountPools()
	rep, err := secondreview.Run(context.Background(), secondreview.Options{
		RepoDir:    *repo,
		BaseRef:    *base,
		HeadRef:    *head,
		Provider:   *provider,
		Force:      *force,
		StudioHome: cfg.StudioHome,
		PoolsCfg:   &poolsCfg,
		Vault:      vault,
	})
	printJSON(rep)
	if err != nil {
		fatalf("独立异构二审失败：%s", redact.Text(err.Error()))
	}
}

func runStandaloneCLI(args []string) {
	fs := flag.NewFlagSet("standalone-run", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	cwd := fs.String("cwd", ".", "工作区目录")
	prompt := fs.String("prompt", "", "执行提示词（必填）")
	readOnly := fs.Bool("readonly", true, "是否强制只读沙箱执行")
	provider := fs.String("provider", "auto", "引擎选择（auto | codex | agy | claude | codebuddy）")
	_ = fs.Parse(args)

	if strings.TrimSpace(*prompt) == "" {
		fatalf("请提供 --prompt 提示词")
	}
	cfg, vault, _ := loadCore(*home)
	providers := cfg.EffectiveExecution().StandaloneProviders
	if p := strings.ToLower(strings.TrimSpace(*provider)); p != "" && p != "auto" {
		providers = []string{p}
	}
	runner := standalone.NewWithPools(cfg.StudioHome, cfg.EffectiveAccountPools(), vault)
	res, err := runner.Run(context.Background(), standalone.RunRequest{
		Prompt:    *prompt,
		CWD:       *cwd,
		ReadOnly:  *readOnly,
		Providers: providers,
	}, nil, nil)
	printJSON(res)
	if err != nil {
		fatalf("独立轻量引擎执行失败：%s", redact.Text(err.Error()))
	}
}

func runTriage(args []string) {
	fs := flag.NewFlagSet("triage", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	push := fs.Bool("push", false, "通过只读日报 Bot 推送拍板清单卡")
	heuristicOnly := fs.Bool("heuristic-only", false, "仅使用本地启发式分类（不调用 Persona 主脑）")
	_ = fs.Parse(args)

	cfg, _, st := loadCore(*home)
	var digBot bridge.Messenger
	if cfg.DigestBot.Enabled {
		digBot = lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
	}
	items := collectUnreadItems(context.Background(), cfg)
	var verifier triage.BatchVerifier
	if !*heuristicOnly {
		if pc, err := persona.NewFromConfig(cfg); err == nil {
			verifier = triage.NewPersonaBatchVerifier(pc, cfg, time.Second)
		}
	}
	runner := triage.NewRunner(cfg, st, digBot, verifier)
	rep, err := runner.Run(context.Background(), items, *push)
	printJSON(rep)
	if err != nil {
		fatalf("未读分拣推送失败：%s", redact.Text(err.Error()))
	}
}

func runAlert(args []string) {
	fs := flag.NewFlagSet("alert", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	severity := fs.String("severity", "P0", "告警级别（P0 | P1 | warn）")
	title := fs.String("title", "", "告警标题（必填）")
	scope := fs.String("scope", "", "受影响接口/范围")
	plan := fs.String("plan", "", "只读止血或回滚建议")
	urgency := fs.String("urgency", "", "加急 DING 通道（auto | app | sms | phone，自动 phone→sms→app 降级）")
	push := fs.Bool("push", false, "通过只读日报 Bot 推送飞书告警卡")
	_ = fs.Parse(args)

	cfg, _, st := loadCore(*home)
	var digBot bridge.Messenger
	if cfg.DigestBot.Enabled {
		digBot = lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
	}
	res, err := alerts.HandleIncident(context.Background(), cfg, st, digBot, alerts.IncidentPayload{
		Severity:     *severity,
		Title:        *title,
		Scope:        *scope,
		RollbackPlan: *plan,
		Urgency:      *urgency,
		PushToLark:   *push,
	})
	printJSON(res)
	if err != nil {
		fatalf("告警发送失败：%s", redact.Text(err.Error()))
	}
}

func runDiffTier(args []string) {
	fs := flag.NewFlagSet("diff-tier", flag.ExitOnError)
	repo := fs.String("repo", ".", "Git 仓库路径")
	base := fs.String("base", "", "基线 ref（留空比较工作区与 HEAD）")
	head := fs.String("head", "", "目标 ref（配合 --base 使用）")
	_ = fs.Parse(args)

	rep, err := difftier.ClassifyGitRepo(context.Background(), *repo, *base, *head)
	if err != nil {
		fatalf("Diff 风险分层失败：%s", redact.Text(err.Error()))
	}
	printJSON(rep)
}

func runDiskGC(args []string) {
	fs := flag.NewFlagSet("disk-gc", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	days := fs.Int("days", diskgc.DefaultMaxAgeDays, "保留天数")
	apply := fs.Bool("apply", false, "实际清理（默认仅 dry-run 演练）")
	_ = fs.Parse(args)

	studioHome := *home
	if studioHome == "" {
		studioHome = config.DefaultHome()
	}
	rep, err := diskgc.Run(config.ExpandHome(studioHome), *days, *apply)
	if err != nil {
		fatalf("磁盘 GC 失败：%s", redact.Text(err.Error()))
	}
	printJSON(rep)
}

func runKBSearch(args []string) {
	fs := flag.NewFlagSet("kb-search", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	query := fs.String("query", "", "检索关键词（支持中英文混合）")
	dirs := fs.String("dirs", "", "检索目录（逗号分隔，默认当前目录）")
	top := fs.Int("top", 8, "返回条数")
	_ = fs.Parse(args)

	if strings.TrimSpace(*query) == "" {
		fatalf("请通过 --query 指定检索关键词")
	}
	studioHome := *home
	if studioHome == "" {
		studioHome = config.DefaultHome()
	}
	studioHome = config.ExpandHome(studioHome)
	var roots []string
	if strings.TrimSpace(*dirs) != "" {
		for _, p := range strings.Split(*dirs, ",") {
			if s := strings.TrimSpace(p); s != "" {
				roots = append(roots, config.ExpandHome(s))
			}
		}
	} else {
		roots = []string{"."}
	}
	hits, totalChunks, err := localkb.Search(roots, filepath.Join(studioHome, "local-kb-index.json"), *query, *top)
	if err != nil {
		fatalf("本地知识检索失败：%s", redact.Text(err.Error()))
	}
	printJSON(map[string]any{"query": *query, "total_chunks": totalChunks, "hits": hits})
}

func runKBSync(args []string) {
	fs := flag.NewFlagSet("kb-sync", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	sourceID := fs.String("source-id", "", "仅同步指定知识源 ID（留空同步全部已启用源）")
	profile := fs.String("profile", "", "显式指定具备 user 登录态的 lark-cli profile")
	dryRun := fs.Bool("dry-run", false, "仅预检配置与目录，不实际下载")
	_ = fs.Parse(args)

	cfg, _, st := loadCore(*home)
	res := kbsync.Sync(context.Background(), cfg, kbsync.SyncOptions{
		OnlySourceID: strings.TrimSpace(*sourceID),
		Profile:      strings.TrimSpace(*profile),
		DryRun:       *dryRun,
	})
	if !*dryRun {
		_ = st.AddAudit("kb_sync", fmt.Sprintf("CLI 云端知识库同步（ok=%v, fetched=%d, unchanged=%d, redactions=%d）", res.OK, res.Fetched, res.Unchanged, res.Redactions))
	}
	printJSON(res)
	if !res.OK {
		os.Exit(1)
	}
}

func runKBStatus(args []string) {
	fs := flag.NewFlagSet("kb-status", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	_ = fs.Parse(args)

	cfg, _, _ := loadCore(*home)
	printJSON(kbsync.Status(cfg))
}

func runKBQuery(args []string) {
	fs := flag.NewFlagSet("kb-query", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	query := fs.String("query", "", "检索关键词（必填）")
	scope := fs.String("scope", "all", "检索范围（all | team | local）")
	role := fs.String("role", "main", "角色权限过滤（main | worker | digest | observer）")
	topK := fs.Int("top-k", 6, "返回条数（1–15）")
	staleDays := fs.Int("stale-days", 0, "过期提醒天数（0 使用配置默认值 90）")
	_ = fs.Parse(args)

	if strings.TrimSpace(*query) == "" {
		fatalf("请通过 --query 指定检索关键词")
	}
	cfg, _, _ := loadCore(*home)
	res := kbsync.Query(cfg, kbsync.QueryOptions{
		Query:     *query,
		Scope:     *scope,
		Role:      *role,
		TopK:      *topK,
		StaleDays: *staleDays,
	})
	printJSON(res)
	if !res.OK {
		os.Exit(1)
	}
}

func runTeamCollab(args []string) {
	if len(args) < 1 {
		fatalf("用法：persona-lark-studio team-collab <status|init-base|feed|check-conflict|claim-work|post-pitfall|post-release> [flags]")
	}
	action := args[0]
	subArgs := args[1:]
	switch action {
	case "status":
		fs := flag.NewFlagSet("team-collab status", flag.ExitOnError)
		home := fs.String("home", "", "Studio 数据目录")
		_ = fs.Parse(subArgs)
		cfg, _, _ := loadCore(*home)
		res := teamcollab.Status(cfg)
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}

	case "init-base":
		fs := flag.NewFlagSet("team-collab init-base", flag.ExitOnError)
		home := fs.String("home", "", "Studio 数据目录")
		name := fs.String("name", "Hub 团队协同黑板", "共享 Base 名称")
		profile := fs.String("profile", "", "具备 user 登录态的 lark-cli profile")
		writeCfg := fs.Bool("write-config", true, "创建成功后写入本地 config.json")
		force := fs.Bool("force", false, "已有 Base 时强制重建并覆盖")
		_ = fs.Parse(subArgs)
		cfg, _, _ := loadCore(*home)
		res := teamcollab.InitBase(context.Background(), cfg, teamcollab.InitBaseOptions{
			Name:        *name,
			Profile:     *profile,
			WriteConfig: *writeCfg,
			Force:       *force,
		})
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}

	case "feed":
		fs := flag.NewFlagSet("team-collab feed", flag.ExitOnError)
		home := fs.String("home", "", "Studio 数据目录")
		hours := fs.Int("hours", 24, "时间窗口（小时）")
		refresh := fs.Bool("refresh", false, "从飞书共享 Base 实时刷新缓存")
		profile := fs.String("profile", "", "具备 user 登录态的 lark-cli profile")
		_ = fs.Parse(subArgs)
		cfg, _, _ := loadCore(*home)
		res := teamcollab.FetchFeed(context.Background(), cfg, teamcollab.FeedOptions{
			Hours:   *hours,
			Refresh: *refresh,
			Profile: *profile,
		})
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}

	case "check-conflict":
		fs := flag.NewFlagSet("team-collab check-conflict", flag.ExitOnError)
		home := fs.String("home", "", "Studio 数据目录")
		repo := fs.String("repo", "", "仓库名")
		branch := fs.String("branch", "", "分支名")
		module := fs.String("module", "", "模块名")
		refresh := fs.Bool("refresh", false, "先实时刷新共享 Base")
		profile := fs.String("profile", "", "具备 user 登录态的 lark-cli profile")
		_ = fs.Parse(subArgs)
		cfg, _, _ := loadCore(*home)
		res := teamcollab.CheckConflict(context.Background(), cfg, teamcollab.ConflictOptions{
			Repo:    *repo,
			Branch:  *branch,
			Module:  *module,
			Refresh: *refresh,
			Profile: *profile,
		})
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}

	case "claim-work":
		fs := flag.NewFlagSet("team-collab claim-work", flag.ExitOnError)
		home := fs.String("home", "", "Studio 数据目录")
		repo := fs.String("repo", "", "仓库名（必填）")
		branch := fs.String("branch", "", "分支名（必填）")
		module := fs.String("module", "", "模块名")
		status := fs.String("status", "进行中", "状态（进行中 | 待审 | 阻塞 | 已完成 | 已取消）")
		summary := fs.String("summary", "", "一句话脱敏摘要")
		notify := fs.Bool("notify-feed", false, "同步发送只读通气播报")
		profile := fs.String("profile", "", "具备 user 登录态的 lark-cli profile")
		_ = fs.Parse(subArgs)
		cfg, _, _ := loadCore(*home)
		res := teamcollab.ClaimWork(context.Background(), cfg, teamcollab.ClaimWorkInput{
			Repo:       *repo,
			Branch:     *branch,
			Module:     *module,
			Status:     *status,
			Summary:    *summary,
			NotifyFeed: *notify,
			Profile:    *profile,
		})
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}

	case "post-pitfall":
		fs := flag.NewFlagSet("team-collab post-pitfall", flag.ExitOnError)
		home := fs.String("home", "", "Studio 数据目录")
		title := fs.String("title", "", "问题标题（必填）")
		tags := fs.String("tags", "", "标签（逗号分隔）")
		symptom := fs.String("symptom", "", "现象摘要")
		rootCause := fs.String("root-cause", "", "根因说明")
		fix := fs.String("fix", "", "解决做法（脱敏）")
		evidenceURL := fs.String("evidence-url", "", "公开参考链接（可选）")
		notify := fs.Bool("notify-feed", false, "同步发送只读通气播报")
		profile := fs.String("profile", "", "具备 user 登录态的 lark-cli profile")
		_ = fs.Parse(subArgs)
		cfg, _, _ := loadCore(*home)
		res := teamcollab.PostPitfall(context.Background(), cfg, teamcollab.PitfallInput{
			Title:       *title,
			Tags:        *tags,
			Symptom:     *symptom,
			RootCause:   *rootCause,
			Fix:         *fix,
			EvidenceURL: *evidenceURL,
			NotifyFeed:  *notify,
			Profile:     *profile,
		})
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}

	case "post-release":
		fs := flag.NewFlagSet("team-collab post-release", flag.ExitOnError)
		home := fs.String("home", "", "Studio 数据目录")
		project := fs.String("project", "", "项目名（必填）")
		version := fs.String("version", "", "版本号（必填）")
		env := fs.String("env", "prod", "环境（prod | staging | dev | open-source）")
		summary := fs.String("summary", "", "变更摘要（脱敏）")
		releaseURL := fs.String("url", "", "发布说明链接（可选）")
		notify := fs.Bool("notify-feed", false, "同步发送只读通气播报")
		profile := fs.String("profile", "", "具备 user 登录态的 lark-cli profile")
		_ = fs.Parse(subArgs)
		cfg, _, _ := loadCore(*home)
		res := teamcollab.PostRelease(context.Background(), cfg, teamcollab.ReleaseInput{
			Project:    *project,
			Version:    *version,
			Env:        *env,
			Summary:    *summary,
			URL:        *releaseURL,
			NotifyFeed: *notify,
			Profile:    *profile,
		})
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}

	default:
		fatalf("未知 team-collab 动作：%s", action)
	}
}

func runDoctor(args []string) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出")
	testCard := fs.Bool("test-card", false, "直接发送一张 Card 2.0 验收测试卡到飞书")
	lane := fs.String("lane", "command", "测试卡通道：command 或 digest")
	_ = fs.Parse(args)

	cfg, vault, _ := loadCore(*home)
	if *testCard {
		mid, err := doctor.SendAcceptanceCard(context.Background(), cfg, *lane, Version)
		if err != nil {
			fatalf("发送验收测试卡失败：%v", redact.Text(err.Error()))
		}
		if *asJSON {
			printJSON(map[string]any{"ok": true, "message_id": mid, "lane": *lane})
			return
		}
		fmt.Printf("已发送飞书 Card 2.0 验收测试卡（message_id=%s），请在飞书中查收。\n", mid)
		return
	}
	rep := doctor.Run(context.Background(), cfg, vault)
	if *asJSON {
		printJSON(rep)
		return
	}
	fmt.Printf("Persona Lark Studio 端到端体检（通过 %d / %d）\n", rep.Passed, rep.Total)
	for _, it := range rep.Items {
		fmt.Printf("  [%-4s] %-22s %s\n", strings.ToUpper(it.Status), it.Name, it.Detail)
	}
}

func runCLIUpdate(args []string) {
	fs := flag.NewFlagSet("cli-update", flag.ExitOnError)
	id := fs.String("id", "all", "CLI 标识（all/agy/codex/claude/codebuddy/lark-cli/agent-browser）")
	dryRun := fs.Bool("dry-run", false, "仅检查忙闲状态，不实际执行更新")
	_ = fs.Parse(args)

	mgr := cliupd.NewManager()
	var res []cliupd.UpdateOutcome
	if *id == "all" {
		res = mgr.UpdateAll(context.Background(), *dryRun)
	} else {
		res = []cliupd.UpdateOutcome{mgr.UpdateOne(context.Background(), *id, *dryRun)}
	}
	printJSON(res)
}

func runBackup(args []string) {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	_ = fs.Parse(args)

	cfg, _, st := loadCore(*home)
	res := backup.RunOnce(context.Background(), cfg)
	if res.OK {
		_ = st.AddAudit("backup", res.Message)
	}
	printJSON(res)
	if !res.OK {
		os.Exit(1)
	}
}

func runService(args []string) {
	if len(args) < 1 {
		fatalf("用法：persona-lark-studio service <install|uninstall|stop|status|drain>")
	}
	action := args[0]
	fs := flag.NewFlagSet("service", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	asJSON := fs.Bool("json", false, "以 JSON 输出状态")
	_ = fs.Parse(args[1:])
	cfg, _, _ := loadCore(*home)

	switch action {
	case "install":
		_, _, _ = prompts.EnsurePersonaSteerSkill(cfg.PersonaHome)
		_, _, _ = prompts.EnsurePersonaMainBrainGuard(cfg.PersonaHome)
		binPath, _ := os.Executable()
		p, err := service.Install(context.Background(), binPath, cfg.StudioHome)
		if err != nil {
			fatalf("注册桥接后台服务失败：%v", err)
		}
		sp, sErr := service.InstallStudio(context.Background(), binPath, cfg.StudioHome, strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE")))
		if sErr != nil {
			fmt.Fprintf(os.Stderr, "警告：注册本地 API 后台服务失败：%v\n", sErr)
		}
		if *asJSON {
			printJSON(map[string]any{"ok": true, "bridge_unit": p, "studio_unit": sp, "runtime": service.RuntimeSummary(cfg.StudioHome)})
			return
		}
		fmt.Println("已注册并启动无黑窗后台服务：")
		fmt.Println("  Bridge:", p)
		if sp != "" {
			fmt.Println("  Studio:", sp)
		}
	case "uninstall":
		if err := service.Uninstall(context.Background()); err != nil {
			fatalf("卸载后台服务失败：%v", err)
		}
		fmt.Println("已停止并卸载后台自启服务，配置与数据完整保留。")
	case "stop":
		if err := service.Stop(context.Background(), cfg.StudioHome); err != nil {
			fatalf("停止后台服务失败：%v", err)
		}
		if *asJSON {
			printJSON(map[string]any{"ok": true, "runtime": service.RuntimeSummary(cfg.StudioHome)})
			return
		}
		fmt.Println("已停止本地后台服务（Bridge + Studio API）。")
	case "status":
		sum := service.RuntimeSummary(cfg.StudioHome)
		if *asJSON {
			printJSON(sum)
			return
		}
		fmt.Printf("Studio API: running=%v pid=%d url=%s\n", sum.StudioRunning, sum.StudioPID, sum.StudioURL)
		fmt.Printf("Bridge:     running=%v pid=%d\n", sum.BridgeRunning, sum.BridgePID)
	case "drain":
		msg, err := service.TriggerDrain(cfg.StudioHome)
		if err != nil {
			fatalf("发送排空信号失败：%v", err)
		}
		fmt.Println(msg)
	default:
		fatalf("未知 service 动作：%s", action)
	}
}

func runLeakCheck(args []string) {
	fs := flag.NewFlagSet("leak-check", flag.ExitOnError)
	dir := fs.String("dir", ".", "待扫描目录")
	deny := fs.String("deny", "", "额外禁词（逗号分隔）")
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	_ = fs.Parse(args)

	var extra []string
	if strings.TrimSpace(*deny) != "" {
		extra = strings.Split(*deny, ",")
	}
	res, err := leakgate.Scan(*dir, extra)
	if err != nil {
		fatalf("零泄露扫描异常：%v", err)
	}
	if *asJSON {
		printJSON(res)
	} else if res.Passed {
		fmt.Printf("PASS: 零泄露打包门禁通过（已扫描 %d 个文件，0 命中）\n", res.ScannedFiles)
	} else {
		fmt.Printf("BLOCKED: 零泄露打包门禁拦截！扫描 %d 个文件，发现 %d 处风险：\n", res.ScannedFiles, len(res.Findings))
		for _, f := range res.Findings {
			fmt.Printf("  - %s:%d [%s] %s\n", f.File, f.Line, f.Rule, f.Sample)
		}
	}
	if !res.Passed {
		os.Exit(1)
	}
}

func parseInboundMessage(ev map[string]any) (bridge.InboundMessage, bool) {
	str := func(m map[string]any, k string) string {
		if m == nil {
			return ""
		}
		s, _ := m[k].(string)
		return s
	}

	// 1. Support lark-cli event consume flat NDJSON format first:
	// {"type":"im.message.receive_v1","message_id":"om_...","chat_id":"oc_...","chat_type":"p2p","message_type":"text","content":"...","sender_id":"ou_...","reply_to":"om_..."}
	if str(ev, "type") == "im.message.receive_v1" || (str(ev, "message_id") != "" && str(ev, "sender_id") != "") {
		if strings.EqualFold(str(ev, "sender_type"), "bot") || strings.EqualFold(str(ev, "sender_type"), "app") {
			return bridge.InboundMessage{}, false
		}
		msgType := str(ev, "message_type")
		if msgType == "" {
			msgType = str(ev, "msg_type")
		}
		text, mediaRefs := lark.ParseMediaRefs(msgType, str(ev, "content"))
		var mentions []string
		if rawMentions, ok := ev["mentions"].([]any); ok {
			for _, rm := range rawMentions {
				if m, ok := rm.(map[string]any); ok {
					if oid, ok := m["id"].(string); ok && oid != "" {
						mentions = append(mentions, oid)
					} else if idObj, ok := m["id"].(map[string]any); ok {
						if oid := str(idObj, "open_id"); oid != "" {
							mentions = append(mentions, oid)
						}
					}
				}
			}
		}
		return bridge.InboundMessage{
			EventID:          str(ev, "event_id"),
			MessageID:        str(ev, "message_id"),
			RootMessageID:    str(ev, "root_id"),
			ReplyToMessageID: str(ev, "reply_to"),
			ChatID:           str(ev, "chat_id"),
			ChatType:         str(ev, "chat_type"),
			MsgType:          msgType,
			SenderOpenID:     str(ev, "sender_id"),
			SenderUnionID:    str(ev, "sender_union_id"),
			Text:             strings.TrimSpace(text),
			Media:            mediaRefs,
			MentionBotIDs:    mentions,
		}, true
	}

	// 2. Fallback: raw nested Lark Open Platform webhook envelope.
	header, _ := ev["header"].(map[string]any)
	event, _ := ev["event"].(map[string]any)
	if event == nil {
		event = ev
	}
	msg, _ := event["message"].(map[string]any)
	sender, _ := event["sender"].(map[string]any)
	if msg == nil || sender == nil {
		return bridge.InboundMessage{}, false
	}
	senderIDs, _ := sender["sender_id"].(map[string]any)
	openID := str(senderIDs, "open_id")
	unionID := str(senderIDs, "union_id")
	eventID := str(header, "event_id")
	mid := str(msg, "message_id")
	rootID := str(msg, "root_id")
	replyTo := str(msg, "parent_id")
	if replyTo == "" {
		replyTo = str(msg, "reply_to")
	}
	chatID := str(msg, "chat_id")
	chatType := str(msg, "chat_type")
	msgType := str(msg, "message_type")
	if msgType == "" {
		msgType = str(msg, "msg_type")
	}

	rawContent := str(msg, "content")
	text, mediaRefs := lark.ParseMediaRefs(msgType, rawContent)
	var mentions []string
	if rawMentions, ok := msg["mentions"].([]any); ok {
		for _, rm := range rawMentions {
			if m, ok := rm.(map[string]any); ok {
				if idObj, ok := m["id"].(map[string]any); ok {
					if oid := str(idObj, "open_id"); oid != "" {
						mentions = append(mentions, oid)
					}
				}
			}
		}
	}
	return bridge.InboundMessage{
		EventID:          eventID,
		MessageID:        mid,
		RootMessageID:    rootID,
		ReplyToMessageID: replyTo,
		ChatID:           chatID,
		ChatType:         chatType,
		MsgType:          msgType,
		SenderOpenID:     openID,
		SenderUnionID:    unionID,
		Text:             strings.TrimSpace(text),
		Media:            mediaRefs,
		MentionBotIDs:    mentions,
	}, true
}

func parseCardAction(ev map[string]any) (bridge.CardAction, bool) {
	str := func(m map[string]any, k string) string {
		if m == nil {
			return ""
		}
		s, _ := m[k].(string)
		return s
	}
	// Support lark-cli event consume flat JSON format first.
	if ev["type"] == "card.action.trigger" && str(ev, "operator_id") != "" {
		rawVal := str(ev, "action_value")
		var val map[string]any
		if rawVal != "" && json.Unmarshal([]byte(rawVal), &val) == nil && val != nil {
			kind := str(val, "kind")
			if kind == "" {
				kind = str(val, "action")
			}
			if kind != "" {
				return bridge.CardAction{
					EventID:       str(ev, "event_id"),
					SenderOpenID:  str(ev, "operator_id"),
					SenderUnionID: str(ev, "operator_union_id"),
					MessageID:     str(ev, "message_id"),
					ChatID:        str(ev, "chat_id"),
					Kind:          kind,
					TaskID:        str(val, "task_id"),
					QuestionID:    str(val, "id"),
					TriageID:      str(val, "triage_id"),
					TodoID:        str(val, "todo_id"),
					TodoSource:    str(val, "source"),
					Label:         str(val, "label"),
				}, true
			}
		}
	}
	// Fallback: raw nested Lark Open Platform callback envelope.
	header, _ := ev["header"].(map[string]any)
	event, _ := ev["event"].(map[string]any)
	if event == nil {
		event = ev
	}
	action, _ := event["action"].(map[string]any)
	operator, _ := event["operator"].(map[string]any)
	ctxObj, _ := event["context"].(map[string]any)
	if action == nil || operator == nil {
		return bridge.CardAction{}, false
	}
	val, _ := action["value"].(map[string]any)
	if val == nil {
		return bridge.CardAction{}, false
	}
	kind := str(val, "kind")
	if kind == "" {
		kind = str(val, "action")
	}
	return bridge.CardAction{
		EventID:       str(header, "event_id"),
		SenderOpenID:  str(operator, "open_id"),
		SenderUnionID: str(operator, "union_id"),
		MessageID:     str(ctxObj, "open_message_id"),
		ChatID:        str(ctxObj, "open_chat_id"),
		Kind:          kind,
		TaskID:        str(val, "task_id"),
		QuestionID:    str(val, "id"),
		TriageID:      str(val, "triage_id"),
		TodoID:        str(val, "todo_id"),
		TodoSource:    str(val, "source"),
		Label:         str(val, "label"),
	}, true
}

func runJournal(args []string) {
	fs := flag.NewFlagSet("journal", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	lane := fs.String("lane", "", "按通道筛选（command | digest）")
	state := fs.String("state", "", "按状态筛选（pending | sending | sent | verified | unknown | dead）")
	event := fs.String("event", "", "按事件筛选（enqueued | claimed_sending | sent | verified | unknown | ...）")
	outboxID := fs.String("outbox", "", "按 Outbox ID 筛选")
	query := fs.String("q", "", "模糊关键词")
	limit := fs.Int("limit", 30, "返回条数上限")
	verify := fs.Bool("verify", false, "校验全量 WAL SHA-256 哈希链防篡改完整性")
	_ = fs.Parse(args)

	_, _, st := loadCore(*home)
	recs, err := st.QueryJournal(store.JournalFilter{
		Lane:     strings.TrimSpace(*lane),
		State:    strings.TrimSpace(*state),
		Event:    strings.TrimSpace(*event),
		OutboxID: strings.TrimSpace(*outboxID),
		Query:    strings.TrimSpace(*query),
		Limit:    *limit,
	})
	if err != nil {
		fatalf("查询投递审计 WAL 失败：%v", err)
	}
	out := map[string]any{
		"ok":             true,
		"outbox_metrics": st.OutboxStats(),
		"write_gate":     st.WriteGateStatus(),
		"leader_lease":   st.CurrentLease(),
		"count":          len(recs),
		"records":        recs,
	}
	if *verify {
		rep, vErr := st.VerifyJournalChain()
		if vErr != nil {
			fatalf("核验投递审计 WAL 失败：%v", vErr)
		}
		out["verify"] = rep
		printJSON(out)
		if !rep.Intact {
			os.Exit(1)
		}
		return
	}
	printJSON(out)
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", a...)
	os.Exit(1)
}
