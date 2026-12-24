// Author: xiaolicheng
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/doctor"
	"github.com/xiao1icheng/persona-lark/internal/envcheck"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/service"
)

func runInit(args []string) {
	if err := runInitWithIO(context.Background(), args, os.Stdin, os.Stdout); err != nil {
		fatalf("%v", err)
	}
}

func runInitWithIO(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(out)
	home := fs.String("home", "", "Persona Lark 数据目录（默认 ~/.persona-lark，兼容 ~/.persona-lark-studio）")
	nonInteractive := fs.Bool("non-interactive", false, "非交互模式（通过参数与环境变量传入，适用于脚本）")
	domain := fs.String("domain", "", "飞书平台域名：larksuite.com 或 feishu.cn")
	cmdAppID := fs.String("app-id", "", "指挥 Bot App ID")
	cmdSecretEnv := fs.String("app-secret-env", "", "读取指挥 Bot App Secret 的环境变量名（避免命令行历史泄露）")
	ownerOpenID := fs.String("owner-open-id", "", "你的飞书 Open ID（选填，用于发验收测试卡）")
	digAppID := fs.String("digest-app-id", "", "只读日报 Bot App ID（选填，留空则先用单 Bot 模式）")
	digSecretEnv := fs.String("digest-secret-env", "", "读取只读日报 Bot App Secret 的环境变量名")
	execMode := fs.String("exec-mode", "", "执行模式：standalone | auto_fallback | persona")
	primaryProvider := fs.String("primary-provider", "", "首选 AI 模型：codex | claude | agy | glm | codebuddy")
	modelAPIKeyEnv := fs.String("model-api-key-env", "", "可选：读取首选模型 API Key 的环境变量名（写入加密保险箱）")
	modelBaseURL := fs.String("model-base-url", "", "可选：自定义模型 API Base URL")
	modelName := fs.String("model-name", "", "可选：自定义模型名")
	rolePreset := fs.String("role-preset", "", "可选：工作角色团队规模预设（minimal | standard | high）")
	skipModel := fs.Bool("skip-model", false, "跳过交互式 AI 模型配置步骤")
	skipSidebar := fs.Bool("skip-sidebar", false, "跳过 Persona 侧边栏与动态端口探测步骤")
	skipVerify := fs.Bool("skip-verify", false, "跳过在线调用飞书开放平台校验 Bot 凭据")
	skipCLISync := fs.Bool("skip-cli-sync", false, "跳过写入 lark-cli profile")
	installSvc := fs.Bool("install-service", false, "保存后自动注册并启动开机后台常驻服务")
	sendCard := fs.Bool("send-test-card", false, "保存后发送一张 Card 2.0 验收测试卡")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, vault, st := loadCore(*home)
	reader := bufio.NewReader(in)
	prompt := func(label, def string) string {
		if def != "" {
			fmt.Fprintf(out, "%s [%s]: ", label, def)
		} else {
			fmt.Fprintf(out, "%s: ", label)
		}
		line, _ := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			return def
		}
		return line
	}
	promptYesNo := func(label string, def bool) bool {
		hint := "y/N"
		if def {
			hint = "Y/n"
		}
		fmt.Fprintf(out, "%s [%s]: ", label, hint)
		line, _ := reader.ReadString('\n')
		v := strings.ToLower(strings.TrimSpace(line))
		if v == "" {
			return def
		}
		return v == "y" || v == "yes"
	}

	fmt.Fprintln(out, "=== Persona Lark 4 步极简初始化向导 ===")
	fmt.Fprintln(out, "")

	// Step 1: Environment + AI CLI check
	fmt.Fprintln(out, "[第 1/4 步] 正在检测本机运行环境与 AI 模型 CLI...")
	envCtx, cancelEnv := context.WithTimeout(ctx, 10*time.Second)
	envRep := envcheck.Run(envCtx, cfg)
	cancelEnv()
	for _, it := range envRep.Items {
		mark := "✓"
		if !it.OK {
			if it.Required {
				mark = "✗"
			} else {
				mark = "!"
			}
		}
		detail := strings.TrimSpace(it.Version)
		if detail == "" {
			detail = strings.TrimSpace(it.Note)
		}
		if !it.OK && strings.TrimSpace(it.InstallCmd) != "" {
			detail = strings.TrimSpace(detail + " · 安装：" + it.InstallCmd)
		}
		fmt.Fprintf(out, "  %s %-18s %s\n", mark, it.Name, detail)
	}
	modelRep := buildModelSetupReport(cfg, "")
	fmt.Fprintf(out, "  AI 模型概况：%s\n", modelRep.Summary)
	fmt.Fprintln(out, "")

	next := *cfg

	// Step 2: AI model & optional API key / role preset setup
	fmt.Fprintln(out, "[第 2/4 步] 配置 AI 模型与工作角色（可随时通过 `persona-lark setup-model` 调整）")
	chosenExecMode := strings.ToLower(strings.TrimSpace(*execMode))
	chosenPrimary := strings.ToLower(strings.TrimSpace(*primaryProvider))
	chosenAPIKey := ""
	if envName := strings.TrimSpace(*modelAPIKeyEnv); envName != "" {
		chosenAPIKey = strings.TrimSpace(os.Getenv(envName))
	}
	chosenBaseURL := strings.TrimSpace(*modelBaseURL)
	chosenModelName := strings.TrimSpace(*modelName)
	chosenPreset := strings.TrimSpace(*rolePreset)

	if !*nonInteractive && !*skipModel {
		defPrimary := modelRep.PrimaryProvider
		if defPrimary == "" {
			defPrimary = "codex"
		}
		chosenPrimary = strings.ToLower(prompt("首选 AI 模型（codex / claude / agy / glm / codebuddy）", defPrimary))
		if chosenPrimary == "gemini" {
			chosenPrimary = "agy"
		}
		if chosenPrimary == "glm" || chosenPrimary == "claude" || chosenPrimary == "codex" {
			chosenAPIKey = prompt("可选：输入该模型的 API Key（写入系统加密保险箱；如已用 CLI OAuth 登录直接回车跳过）", "")
			if chosenAPIKey != "" {
				defBase := ""
				if chosenPrimary == "glm" {
					defBase = accountpool.DefaultGLMBaseURL
				}
				chosenBaseURL = prompt("可选：自定义 API Base URL（默认回车跳过）", defBase)
				chosenModelName = prompt("可选：自定义模型名（默认回车跳过）", "")
			}
		}
		chosenPreset = prompt("工作角色团队规模预设（standard 9人 / minimal 2人 / high 13人，回车保留当前）", "")
	}

	if chosenExecMode != "" {
		switch chosenExecMode {
		case "standalone", "auto_fallback", "persona":
			ec := next.EffectiveExecution()
			ec.Mode = chosenExecMode
			next.Execution = &ec
		default:
			return fmt.Errorf("无效执行模式 %q（仅支持 standalone / auto_fallback / persona）", chosenExecMode)
		}
	}
	if chosenPrimary != "" {
		if chosenPrimary == "gemini" {
			chosenPrimary = "agy"
		}
		switch chosenPrimary {
		case "codex", "claude", "agy", "glm", "codebuddy":
			ec := next.EffectiveExecution()
			ec.StandaloneProviders = reorderStandaloneProviders(ec.StandaloneProviders, chosenPrimary)
			next.Execution = &ec
			switch chosenPrimary {
			case "codex", "claude", "agy":
				_ = models.SwitchMode(&next.Models, chosenPrimary)
			case "glm":
				_ = models.SwitchMode(&next.Models, "claude")
			}
		default:
			return fmt.Errorf("无效首选模型 %q（支持 codex / claude / agy / glm / codebuddy）", chosenPrimary)
		}
	}
	if chosenAPIKey != "" {
		normProv := config.NormalizePoolProvider(chosenPrimary)
		if normProv == "" {
			normProv = "claude"
		}
		accID := normProv + "-primary"
		secretKey := fmt.Sprintf("pool_%s_%s_key", normProv, accID)
		if err := vault.Set(secretKey, chosenAPIKey); err != nil {
			return fmt.Errorf("写入模型 API Key 到加密保险箱失败：%w", err)
		}
		if normProv == "glm" && chosenBaseURL == "" {
			chosenBaseURL = accountpool.DefaultGLMBaseURL
		}
		pcfg := next.EffectiveProviderPool(normProv)
		entry := config.ProviderAccountConfig{
			ID:        accID,
			Label:     accountpool.ProviderDisplayName(normProv) + " · 主账号",
			SecretKey: secretKey,
			BaseURL:   chosenBaseURL,
			Model:     chosenModelName,
			Priority:  1,
			Enabled:   true,
		}
		replaced := false
		for i := range pcfg.Accounts {
			if pcfg.Accounts[i].ID == accID {
				pcfg.Accounts[i] = entry
				replaced = true
				break
			}
		}
		if !replaced {
			pcfg.Accounts = append([]config.ProviderAccountConfig{entry}, pcfg.Accounts...)
		}
		next.SetProviderPool(normProv, pcfg)
		fmt.Fprintf(out, "  ✓ 已加密写入 %s API Key\n", accountpool.ProviderDisplayName(normProv))
	}
	if chosenPreset != "" {
		roles, err := config.WorkRolePreset(chosenPreset)
		if err != nil {
			return err
		}
		next.WorkRoles = roles
		fmt.Fprintf(out, "  ✓ 已应用工作角色团队预设「%s」（共 %d 个角色）\n", chosenPreset, len(roles))
	}
	fmt.Fprintln(out, "")

	// Step 3: Bot configuration (Command Bot required, Digest Bot optional)
	fmt.Fprintln(out, "[第 3/4 步] 绑定飞书机器人（指挥 Bot 必填，日报 Bot 可留空先用单 Bot 跑通）")
	dom := strings.TrimSpace(*domain)
	if dom == "" {
		dom = cfg.CommandBot.Domain
		if dom == "" {
			dom = "larksuite.com"
		}
		if !*nonInteractive {
			dom = prompt("飞书平台域名（larksuite.com 国际版 / feishu.cn 国内版）", dom)
		}
	}
	if dom != "feishu.cn" && dom != "larksuite.com" {
		return fmt.Errorf("无效平台域名 %q，请填 larksuite.com 或 feishu.cn", dom)
	}

	appID := strings.TrimSpace(*cmdAppID)
	if appID == "" && !*nonInteractive {
		appID = prompt("指挥 Bot App ID（形如 cli_xxxx）", cfg.CommandBot.AppID)
	}
	if appID == "" {
		return errors.New("未填写指挥 Bot App ID，初始化已取消")
	}

	cmdSecret := ""
	if envName := strings.TrimSpace(*cmdSecretEnv); envName != "" {
		cmdSecret = strings.TrimSpace(os.Getenv(envName))
	}
	if cmdSecret == "" && !*nonInteractive {
		cmdSecret = prompt("指挥 Bot App Secret（写入系统加密保险箱，留空保留已存密钥）", "")
	}

	ownerID := strings.TrimSpace(*ownerOpenID)
	if ownerID == "" && !*nonInteractive {
		ownerID = prompt("你的飞书 Open ID（选填，形如 ou_xxxx，用于接收测试卡与白名单）", cfg.OwnerOpenID)
	}

	digestID := strings.TrimSpace(*digAppID)
	digestSecret := ""
	if envName := strings.TrimSpace(*digSecretEnv); envName != "" {
		digestSecret = strings.TrimSpace(os.Getenv(envName))
	}
	if digestID == "" && !*nonInteractive {
		digestID = prompt("只读日报 Bot App ID（选填，直接回车跳过、先跑单 Bot 模式）", cfg.DigestBot.AppID)
	}
	if digestID != "" && digestSecret == "" && !*nonInteractive {
		digestSecret = prompt("只读日报 Bot App Secret（留空保留已存密钥）", "")
	}

	next.CommandBot.Enabled = true
	next.CommandBot.Domain = dom
	next.CommandBot.AppID = appID
	if strings.TrimSpace(next.CommandBot.Profile) == "" {
		next.CommandBot.Profile = "command-bot"
	}
	if digestID != "" {
		next.DigestBot.Enabled = true
		next.DigestBot.Domain = dom
		next.DigestBot.AppID = digestID
		if strings.TrimSpace(next.DigestBot.Profile) == "" {
			next.DigestBot.Profile = "digest-bot"
		}
	} else {
		next.DigestBot.Enabled = false
		next.DigestBot.AppID = ""
	}
	if ownerID != "" {
		next.OwnerOpenID = ownerID
	}

	// Dynamic Persona Hub URL discovery (never assume 18660 when hub.json specifies another port).
	if hubURL, hubSrc := persona.ResolveHubURL(next.PersonaHome, next.PersonaURL); hubURL != "" && hubSrc == "hub.json" {
		next.PersonaURL = hubURL
	}

	if err := next.Validate(); err != nil {
		return fmt.Errorf("配置校验失败：%w", err)
	}

	if !*skipVerify && cmdSecret != "" {
		fmt.Fprintln(out, "正在向飞书开放平台校验指挥 Bot 凭据...")
		vRes := lark.VerifyBotCredentials(ctx, dom, appID, cmdSecret)
		if !vRes.OK {
			return fmt.Errorf("指挥 Bot 凭据校验失败：%s", redact.Text(vRes.Error))
		}
		if vRes.BotName != "" {
			next.CommandBot.BotName = vRes.BotName
		}
		if vRes.BotOpenID != "" {
			next.CommandBot.BotOpenID = vRes.BotOpenID
		}
		fmt.Fprintf(out, "  ✓ 指挥 Bot 校验通过：%s\n", next.CommandBot.BotName)
	}
	if !*skipVerify && digestID != "" && digestSecret != "" {
		fmt.Fprintln(out, "正在校验只读日报 Bot 凭据...")
		vRes := lark.VerifyBotCredentials(ctx, dom, digestID, digestSecret)
		if !vRes.OK {
			return fmt.Errorf("日报 Bot 凭据校验失败：%s", redact.Text(vRes.Error))
		}
		if vRes.BotName != "" {
			next.DigestBot.BotName = vRes.BotName
		}
		if vRes.BotOpenID != "" {
			next.DigestBot.BotOpenID = vRes.BotOpenID
		}
		fmt.Fprintf(out, "  ✓ 日报 Bot 校验通过：%s\n", next.DigestBot.BotName)
	}

	if cmdSecret != "" {
		if err := vault.Set("command_bot_secret", cmdSecret); err != nil {
			return fmt.Errorf("写入指挥 Bot 加密凭据失败：%w", err)
		}
	}
	if digestSecret != "" {
		if err := vault.Set("digest_bot_secret", digestSecret); err != nil {
			return fmt.Errorf("写入日报 Bot 加密凭据失败：%w", err)
		}
	}

	if _, err := config.Save(&next); err != nil {
		return fmt.Errorf("保存配置失败：%w", err)
	}
	_ = st.AddAudit("cli_init", "通过 4 步初始化向导完成模型与飞书机器人配置")
	fmt.Fprintf(out, "  ✓ 配置已保存至 %s（全部密钥已加密入库）\n", next.StudioHome)
	if updated, sp, sErr := prompts.EnsurePersonaSteerSkill(next.PersonaHome); sErr == nil && sp != "" {
		if updated {
			fmt.Fprintf(out, "  ✓ 已自动写入 SuperAgent 并行任务中途纠偏技能：%s\n", sp)
		}
	}
	if updated, gp, gErr := prompts.EnsurePersonaMainBrainGuard(next.PersonaHome); gErr == nil && len(gp) > 0 && updated {
		fmt.Fprintf(out, "  ✓ 已自动安装主脑轻量化防占线守卫（%d 项配置与规则）\n", len(gp))
	}

	if !*skipCLISync {
		if cmdSecret != "" {
			if err := lark.InitCLIProfile(ctx, next.LarkBin, next.CommandBot.Profile, dom, next.CommandBot.AppID, cmdSecret); err != nil {
				fmt.Fprintf(out, "  ! 同步指挥 Bot lark-cli profile 失败（可稍后重试）：%s\n", redact.Text(err.Error()))
			} else {
				fmt.Fprintf(out, "  ✓ 已写入 lark-cli profile：%s\n", next.CommandBot.Profile)
			}
		}
		if digestID != "" && digestSecret != "" {
			if err := lark.InitCLIProfile(ctx, next.LarkBin, next.DigestBot.Profile, dom, next.DigestBot.AppID, digestSecret); err != nil {
				fmt.Fprintf(out, "  ! 同步日报 Bot lark-cli profile 失败（可稍后重试）：%s\n", redact.Text(err.Error()))
			} else {
				fmt.Fprintf(out, "  ✓ 已写入 lark-cli profile：%s\n", next.DigestBot.Profile)
			}
		}
	}
	fmt.Fprintln(out, "")

	// Step 4: Register daemon, auto-wire Persona sidebar, and optional smoke-test card
	fmt.Fprintln(out, "[第 4/4 步] 启动常驻后台服务、配置侧边栏与连通性验证")
	wantInstall := *installSvc
	if !*nonInteractive && !wantInstall {
		wantInstall = promptYesNo("是否现在注册开机常驻后台服务（Bridge + 本地 API）？", true)
	}
	if wantInstall {
		binPath, _ := os.Executable()
		unit, err := service.Install(ctx, binPath, next.StudioHome)
		if err != nil {
			fmt.Fprintf(out, "  ! 注册桥接服务失败：%s\n", redact.Text(err.Error()))
		} else {
			fmt.Fprintf(out, "  ✓ 已注册并启动桥接服务：%s\n", unit)
		}
		if sUnit, sErr := service.InstallStudio(ctx, binPath, next.StudioHome, strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE"))); sErr != nil {
			fmt.Fprintf(out, "  ! 注册本地 API 服务失败：%s\n", redact.Text(sErr.Error()))
		} else if sUnit != "" {
			fmt.Fprintf(out, "  ✓ 已注册本地 API 服务：%s\n", sUnit)
		}
	}

	wantCard := *sendCard
	if !*nonInteractive && !wantCard && (strings.TrimSpace(next.OwnerOpenID) != "" || strings.TrimSpace(next.OwnerChatID) != "") {
		wantCard = promptYesNo("是否现在向你的飞书发一张 Card 2.0 验收测试卡？", true)
	}
	if wantCard {
		mid, err := doctor.SendAcceptanceCard(ctx, &next, "command", Version)
		if err != nil {
			fmt.Fprintf(out, "  ! 发送测试卡失败：%s\n", redact.Text(err.Error()))
		} else {
			fmt.Fprintf(out, "  ✓ 已发送验收测试卡（message_id=%s），请在飞书中查收\n", mid)
		}
	}

	fmt.Fprintln(out, "")
	if !*skipSidebar {
		hubURL, _ := persona.ResolveHubURL(next.PersonaHome, next.PersonaURL)
		fmt.Fprintf(out, "初始化完成！接下来你可以：\n")
		fmt.Fprintf(out, "  1. 浏览器免密打开 Persona 控制台：persona-lark persona-login --target browser --open（探测地址：%s → 左侧栏进入「飞书协同」）\n", hubURL)
		fmt.Fprintf(out, "  2. Lark/飞书左侧栏免密打开 Persona：persona-lark persona-login --target lark --open（或直接点击入口链接：%s，切勿将该入口链接贴进 Persona 登录框）\n", persona.LarkSidebarAppLink(dom, hubURL))
		fmt.Fprintf(out, "  3. 如页面要求粘贴登录链接：persona-lark persona-login --target copy（一键生成本机专属登录链接）；同步扩展：persona-lark setup-sidebar\n")
	} else {
		fmt.Fprintln(out, "初始化完成！")
	}
	return nil
}
