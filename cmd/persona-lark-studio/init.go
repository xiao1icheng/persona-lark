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

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/doctor"
	"github.com/xiao1icheng/persona-lark-studio/internal/envcheck"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/prompts"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/service"
)

func runInit(args []string) {
	if err := runInitWithIO(context.Background(), args, os.Stdin, os.Stdout); err != nil {
		fatalf("%v", err)
	}
}

func runInitWithIO(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(out)
	home := fs.String("home", "", "Studio 数据目录（默认 ~/.persona-lark-studio）")
	nonInteractive := fs.Bool("non-interactive", false, "非交互模式（通过参数与环境变量传入，适用于脚本）")
	domain := fs.String("domain", "", "飞书平台域名：larksuite.com 或 feishu.cn")
	cmdAppID := fs.String("app-id", "", "指挥 Bot App ID")
	cmdSecretEnv := fs.String("app-secret-env", "", "读取指挥 Bot App Secret 的环境变量名（避免命令行历史泄露）")
	ownerOpenID := fs.String("owner-open-id", "", "你的飞书 Open ID（选填，用于发验收测试卡）")
	digAppID := fs.String("digest-app-id", "", "只读日报 Bot App ID（选填，留空则先用单 Bot 模式）")
	digSecretEnv := fs.String("digest-secret-env", "", "读取只读日报 Bot App Secret 的环境变量名")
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

	fmt.Fprintln(out, "=== 飞书协同（Persona Lark）3 步极简初始化向导 ===")
	fmt.Fprintln(out, "")

	// Step 1: Environment check
	fmt.Fprintln(out, "[第 1/3 步] 正在检测本机环境...")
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
	fmt.Fprintln(out, "")

	// Step 2: Bot configuration (Command Bot required, Digest Bot optional)
	fmt.Fprintln(out, "[第 2/3 步] 绑定飞书机器人（指挥 Bot 必填，日报 Bot 可留空先用单 Bot 跑通）")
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

	next := *cfg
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
	_ = st.AddAudit("cli_init", "通过命令行 init 向导完成飞书机器人初始化")
	fmt.Fprintf(out, "  ✓ 配置已保存至 %s（密钥已加密入库）\n", next.StudioHome)
	if updated, sp, sErr := prompts.EnsurePersonaSteerSkill(next.PersonaHome); sErr == nil && sp != "" {
		if updated {
			fmt.Fprintf(out, "  ✓ 已自动写入 SuperAgent 并行任务中途纠偏技能：%s\n", sp)
		}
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
				fmt.Fprintf(out, "  ! 同步日报 Bot lark-cli profile 失败：%s\n", redact.Text(err.Error()))
			} else {
				fmt.Fprintf(out, "  ✓ 已写入 lark-cli profile：%s\n", next.DigestBot.Profile)
			}
		}
	}
	fmt.Fprintln(out, "")

	// Step 3: Register daemon & optional smoke-test card
	fmt.Fprintln(out, "[第 3/3 步] 启动常驻后台服务并验证连通")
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
	fmt.Fprintln(out, "初始化完成！如使用 Persona，请直接在侧边栏打开「飞书协同」扩展。")
	return nil
}
