// Author: xiaolicheng
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/alerts"
	"github.com/xiao1icheng/persona-lark/internal/archive"
	"github.com/xiao1icheng/persona-lark/internal/backup"
	"github.com/xiao1icheng/persona-lark/internal/bridge"
	"github.com/xiao1icheng/persona-lark/internal/cliupd"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/difftier"
	"github.com/xiao1icheng/persona-lark/internal/diskgc"
	"github.com/xiao1icheng/persona-lark/internal/doctor"
	"github.com/xiao1icheng/persona-lark/internal/kbsync"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/leakgate"
	"github.com/xiao1icheng/persona-lark/internal/localkb"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/scheduler"
	"github.com/xiao1icheng/persona-lark/internal/secondreview"
	"github.com/xiao1icheng/persona-lark/internal/service"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"github.com/xiao1icheng/persona-lark/internal/teamcollab"
	"github.com/xiao1icheng/persona-lark/internal/triage"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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
