// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/service"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"github.com/xiao1icheng/persona-lark/internal/studio"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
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

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", a...)
	os.Exit(1)
}
