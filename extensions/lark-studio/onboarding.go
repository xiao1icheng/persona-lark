// Author: xiaolicheng
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

const macStudioPlistName = "com.persona-lark-studio.inbox.plist"

type studioEnvReport struct {
	OK     bool `json:"ok"`
	Report struct {
		Items []struct {
			Name       string `json:"name"`
			Required   bool   `json:"required"`
			OK         bool   `json:"ok"`
			Version    string `json:"version"`
			InstallCmd string `json:"install_cmd"`
			Note       string `json:"note"`
		} `json:"items"`
	} `json:"report"`
}

type studioLarkProfilesResp struct {
	OK                     bool   `json:"ok"`
	RecommendedUserProfile string `json:"recommended_user_profile"`
	Error                  string `json:"error"`
	Profiles               []struct {
		Name         string `json:"name"`
		HasUserLogin bool   `json:"has_user_login"`
		Active       bool   `json:"active"`
	} `json:"profiles"`
}

type studioBotVerifyResp struct {
	OK        bool   `json:"ok"`
	BotName   string `json:"bot_name"`
	BotOpenID string `json:"bot_open_id"`
	Error     string `json:"error"`
}

// isStudioOnline probes the lightweight local loopback config API without hitting Persona Hub
// or slow subprocess probes, falling back to /api/overview only if a legacy server returns 404.
func (a *app) isStudioOnline(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var cfg map[string]any
	err := a.callStudioAPI(probeCtx, http.MethodGet, "/api/config", nil, &cfg)
	if err == nil {
		return true
	}
	if strings.Contains(err.Error(), "HTTP 404") || strings.Contains(err.Error(), "独立网页控制台已下线") {
		var ov map[string]any
		return a.callStudioAPI(probeCtx, http.MethodGet, "/api/overview", nil, &ov) == nil
	}
	return false
}

// isStudioTimeoutErr distinguishes an overloaded/slow live local Studio response from a stopped daemon.
func isStudioTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "client.timeout") || strings.Contains(low, "deadline exceeded") || strings.Contains(low, "i/o timeout")
}

// findStudioBinary locates the persona-lark (or legacy persona-lark-studio) executable from controlled local paths.
func (a *app) findStudioBinary() string {
	candidates := []string{}
	if strings.TrimSpace(a.studioBin) != "" {
		candidates = append(candidates, expandHome(a.studioBin))
	}
	home := a.resolveHome()
	binNames := []string{"persona-lark", "persona-lark-studio"}
	if runtime.GOOS == "windows" {
		binNames = []string{"persona-lark.exe", "persona-lark-studio.exe"}
	}
	for _, binName := range binNames {
		candidates = append(candidates, filepath.Join(home, binName))
		if exe, err := os.Executable(); err == nil && exe != "" {
			exeDir := filepath.Dir(exe)
			candidates = append(candidates,
				filepath.Join(exeDir, binName),
				filepath.Join(filepath.Dir(exeDir), binName),
			)
		}
		if uh, err := os.UserHomeDir(); err == nil && uh != "" {
			candidates = append(candidates, filepath.Join(uh, ".local", "bin", binName))
		}
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	for _, name := range []string{"persona-lark", "persona-lark-studio"} {
		if p, err := exec.LookPath(name); err == nil && p != "" {
			return p
		}
	}
	return ""
}

// startLocalStudioBackend launches the local loopback 18770 API service on demand so first-time users
// never need to open a terminal or remember port numbers.
func (a *app) startLocalStudioBackend(ctx context.Context) (string, error) {
	if a.isStudioOnline(ctx) {
		return "本地飞书协同后台已在运行", nil
	}
	if a.startBackendFn != nil {
		return a.startBackendFn(ctx)
	}

	home := a.resolveHome()
	if err := os.MkdirAll(filepath.Join(home, "logs"), 0o700); err != nil {
		return "", fmt.Errorf("创建本地目录失败：%w", err)
	}

	startedVia := ""
	if runtime.GOOS == "darwin" {
		if uh, err := os.UserHomeDir(); err == nil && uh != "" {
			plistPath := filepath.Join(uh, "Library", "LaunchAgents", macStudioPlistName)
			if _, err := os.Stat(plistPath); err == nil {
				domain := fmt.Sprintf("gui/%d", os.Getuid())
				label := domain + "/com.persona-lark-studio.inbox"
				if exec.CommandContext(ctx, "launchctl", "kickstart", "-k", label).Run() == nil ||
					exec.CommandContext(ctx, "launchctl", "bootstrap", domain, plistPath).Run() == nil {
					startedVia = "launchd 常驻服务"
				}
			}
		}
	}

	if startedVia == "" {
		startScript := filepath.Join(home, "start-inbox.sh")
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(startScript); err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
				cmd := exec.Command("/bin/sh", startScript)
				cmd.Dir = home
				if err := cmd.Start(); err == nil {
					_ = cmd.Process.Release()
					startedVia = "start-inbox.sh"
				}
			}
		}
	}

	if startedVia == "" {
		bin := a.findStudioBinary()
		if bin == "" {
			return "", errors.New("未找到 persona-lark-studio 主程序，请先下载安装到 ~/.persona-lark-studio/ 或 PATH 后重试")
		}
		outLog, err := os.OpenFile(filepath.Join(home, "logs", "studio.out.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return "", fmt.Errorf("打开日志文件失败：%w", err)
		}
		errLog, err := os.OpenFile(filepath.Join(home, "logs", "studio.err.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			_ = outLog.Close()
			return "", fmt.Errorf("打开错误日志文件失败：%w", err)
		}
		cmd := exec.Command(bin, "studio", "--home", home, "--port", "18770")
		cmd.Dir = home
		cmd.Stdout = outLog
		cmd.Stderr = errLog
		err = cmd.Start()
		_ = outLog.Close()
		_ = errLog.Close()
		if err != nil {
			return "", fmt.Errorf("启动本地后台失败：%w", err)
		}
		_ = cmd.Process.Release()
		startedVia = filepath.Base(bin)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a.isStudioOnline(ctx) {
			return "本地飞书协同后台已启动并连接就绪（" + startedVia + "）", nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("已触发启动（%s），但 5 秒内尚未检测到接口就绪，请稍后点「重新连接」或检查 %s", startedVia, filepath.Join(home, "logs"))
}

// busyBackendSection renders a retry-first card when the local backend timed out under high load,
// preventing users from reflexively force-restarting a healthy daemon.
func busyBackendSection(sectionTitle, refreshAction string) wire.Section {
	return wire.Section{
		Title: sectionTitle,
		Items: []wire.Component{
			{
				Type:     wire.ComponentEmpty,
				Title:    "本地飞书协同后台响应超时（系统较忙）",
				Subtitle: "后台服务仍在运行，当前高负载导致接口响应偏慢。请直接点「重新连接」刷新，无需反复重启后台。",
				Icon:     "clock",
			},
			{
				Type:   wire.ComponentButton,
				Title:  "重新连接",
				Action: &wire.Action{ID: refreshAction},
			},
		},
	}
}

// backendErrorSection routes timeout errors to busyBackendSection and true unreachable errors to offlineBackendSection.
func backendErrorSection(err error, sectionTitle, offlineTitle, refreshAction string) wire.Section {
	if isStudioTimeoutErr(err) {
		return busyBackendSection(sectionTitle, refreshAction)
	}
	return offlineBackendSection(sectionTitle, offlineTitle, refreshAction)
}

// offlineBackendSection renders a unified one-click startup card across all four sidebar pages.
func offlineBackendSection(sectionTitle, emptyTitle, refreshAction string) wire.Section {
	return wire.Section{
		Title: sectionTitle,
		Items: []wire.Component{
			{
				Type:     wire.ComponentEmpty,
				Title:    emptyTitle,
				Subtitle: "点击下方「一键启动本地后台」即可自动拉起并连接，无需手动开终端或记端口。",
				Icon:     "warning",
			},
			{
				Type:   wire.ComponentButton,
				Title:  "一键启动本地后台",
				Action: &wire.Action{ID: "start_studio"},
			},
			{
				Type:   wire.ComponentButton,
				Title:  "重新连接",
				Action: &wire.Action{ID: refreshAction},
			},
		},
	}
}

func isBotInitialized(cfg studioConfig) bool {
	return cfg.CommandBot.Enabled && (strings.TrimSpace(cfg.CommandBot.AppID) != "" || strings.TrimSpace(cfg.CommandBot.BotName) != "")
}

// onboardingSection renders the 3-step zero-terminal setup guide when the backend is offline or uninitialized,
// or when an existing user explicitly expands it to adjust bot credentials.
func (a *app) onboardingSection(ctx context.Context, r *ext.UIRequest, s page, cfg studioConfig, online bool) *wire.Section {
	if !online {
		sec := offlineBackendSection(
			"快速上手 · 启动本地后台",
			"本地飞书协同后台尚未运行",
			"refresh",
		)
		return &sec
	}

	botReady := isBotInitialized(cfg)
	if botReady && !s.ShowSetup {
		return nil
	}

	// Step 1: live probe environment + personal lark-cli login status + overview model/applink status
	var envResp studioEnvReport
	_ = a.callStudioAPI(ctx, http.MethodGet, "/api/env", nil, &envResp)
	var profResp studioLarkProfilesResp
	_ = a.callStudioAPI(ctx, http.MethodGet, "/api/lark/profiles", nil, &profResp)
	var ovResp struct {
		LarkSidebarAppLink string `json:"lark_sidebar_applink"`
		PersonaURL         string `json:"persona_url"`
		WorkRolesEnabled   int    `json:"work_roles_enabled"`
		AccountPools       struct {
			Total   int `json:"total"`
			Healthy int `json:"healthy"`
		} `json:"account_pools"`
	}
	_ = a.callStudioAPI(ctx, http.MethodGet, "/api/overview", nil, &ovResp)

	envPass, envWarn := 0, 0
	var envNotes []string
	for _, it := range envResp.Report.Items {
		if it.OK {
			envPass++
		} else if it.Required {
			envWarn++
			if len(envNotes) < 3 {
				envNotes = append(envNotes, fmt.Sprintf("%s：%s", it.Name, nonEmpty(it.Note, nonEmpty(it.InstallCmd, "未安装"))))
			}
		}
	}
	envSub := fmt.Sprintf("必填环境全部就绪（通过 %d 项）", envPass)
	envBadge := &wire.Badge{Text: "就绪", Tone: wire.TonePositive}
	if envWarn > 0 {
		envSub = fmt.Sprintf("通过 %d 项 · 必填待处理 %d 项（%s）", envPass, envWarn, strings.Join(envNotes, "；"))
		envBadge = &wire.Badge{Text: fmt.Sprintf("%d 项待补", envWarn), Tone: wire.ToneCaution}
	}

	larkSub := "未检测到个人飞书登录；如需开启私聊/老板雷达或云端知识库，可在终端运行 lark-cli auth login"
	larkBadge := &wire.Badge{Text: "可选未登录", Tone: wire.ToneNeutral}
	if strings.TrimSpace(profResp.RecommendedUserProfile) != "" {
		larkSub = "已检测到个人飞书身份：" + profResp.RecommendedUserProfile
		larkBadge = &wire.Badge{Text: "已登录", Tone: wire.TonePositive}
	}

	domainVal := strings.TrimSpace(cfg.CommandBot.Domain)
	if domainVal != "feishu.cn" && domainVal != "larksuite.com" {
		domainVal = "larksuite.com"
	}

	items := []wire.Component{
		{
			Type:  wire.ComponentText,
			Style: wire.TextStyleSecondary,
			Text:  "只需 3 步即可在飞书中使用：先确认环境 → 填 1 个指挥 Bot（日报 Bot 可先留空）→ 注册后台并发送验证卡。全部密钥直接写入系统加密保险箱。",
		},
		{
			Type:     wire.ComponentRow,
			Key:      "setup_step1_env",
			Title:    "第 1 步 · 本机环境自检",
			Subtitle: envSub,
			Icon:     "gauge",
			Badge:    envBadge,
			Action:   &wire.Action{ID: "refresh"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "setup_step1_lark",
			Title:    "第 1 步 · 个人飞书 CLI 登录态",
			Subtitle: larkSub,
			Icon:     "bell",
			Badge:    larkBadge,
			Action:   &wire.Action{ID: "refresh"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "setup_step1_model",
			Title:    "第 1 步 · AI 模型与工作角色",
			Subtitle: fmt.Sprintf("当前账号池 %d/%d 可用 · %d 个工作角色（可在左侧「多模型与工作角色」新增模型或自定义扩容角色）", ovResp.AccountPools.Healthy, ovResp.AccountPools.Total, ovResp.WorkRolesEnabled),
			Icon:     "plug",
			Badge: &wire.Badge{
				Text: func() string {
					if ovResp.AccountPools.Total > 0 {
						return "已配置"
					}
					return "建议配置"
				}(),
				Tone: func() string {
					if ovResp.AccountPools.Total > 0 {
						return wire.TonePositive
					}
					return wire.ToneCaution
				}(),
			},
			Action: &wire.Action{ID: "refresh"},
		},
		{Type: wire.ComponentDivider},
		{
			Type:  wire.ComponentText,
			Text:  "第 2 步 · 绑定飞书机器人（指挥 Bot 必填，日报 Bot 选填）",
		},
		{
			Type:  wire.ComponentField,
			Name:  "setup_domain",
			Label: "飞书 / Lark 平台版本",
			Kind:  wire.FieldKindChoice,
			Value: domainVal,
			Choices: []wire.Choice{
				{Value: "larksuite.com", Title: "Lark 国际版（larksuite.com）"},
				{Value: "feishu.cn", Title: "飞书国内版（feishu.cn）"},
			},
		},
		{
			Type:        wire.ComponentField,
			Name:        "setup_cmd_app_id",
			Label:       "指挥 Bot App ID（必填）",
			Kind:        wire.FieldKindText,
			Value:       cfg.CommandBot.AppID,
			Placeholder: "cli_xxxxxxxxxxxxxxxx",
		},
		{
			Type:        wire.ComponentField,
			Name:        "setup_cmd_secret",
			Label:       "指挥 Bot App Secret（密文写入保险箱，修改时留空则保留原密钥）",
			Kind:        wire.FieldKindSecret,
			Placeholder: "粘贴 App Secret（绝不明文保存）",
		},
		{
			Type:        wire.ComponentField,
			Name:        "setup_owner_open_id",
			Label:       "你的飞书 Open ID（选填，用于发验收测试卡与白名单）",
			Kind:        wire.FieldKindText,
			Value:       cfg.OwnerOpenID,
			Placeholder: "ou_xxxxxxxxxxxxxxxx",
		},
		{
			Type:        wire.ComponentField,
			Name:        "setup_dig_app_id",
			Label:       "只读日报 Bot App ID（选填，留空则先以单 Bot 模式跑通）",
			Kind:        wire.FieldKindText,
			Value:       cfg.DigestBot.AppID,
			Placeholder: "留空即可先用单 Bot",
		},
		{
			Type:        wire.ComponentField,
			Name:        "setup_dig_secret",
			Label:       "只读日报 Bot App Secret（选填）",
			Kind:        wire.FieldKindSecret,
			Placeholder: "未填日报 Bot App ID 时留空",
		},
		{
			Type:   wire.ComponentButton,
			Title:  "验证凭据并保存",
			Action: &wire.Action{ID: "setup_save_bots", Submit: true},
		},
		{Type: wire.ComponentDivider},
		{
			Type:  wire.ComponentText,
			Text:  "第 3 步 · 注册开机后台服务并发送测试卡",
		},
		{
			Type:     wire.ComponentRow,
			Key:      "setup_step3_service",
			Title:    "一键注册并启动开机后台服务",
			Subtitle: "自动注册桥接引擎与本地 API 常驻服务，电脑重启自动恢复",
			Icon:     "refresh",
			Action:   &wire.Action{ID: "setup_install_service"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "setup_step3_card",
			Title:    "发送飞书验收测试卡",
			Subtitle: "向你的飞书发一张 Card 2.0 测试卡，收到即表示全链路打通",
			Icon:     "check",
			Action:   &wire.Action{ID: "setup_send_test_card"},
		},
	}
	if link := strings.TrimSpace(ovResp.LarkSidebarAppLink); strings.HasPrefix(link, "https://applink.") {
		items = append(items, wire.Component{
			Type:  wire.ComponentLink,
			Title: "在桌面端 Lark / 飞书左侧主导航栏打开 Persona 侧边栏",
			URL:   link,
		})
	}

	if botReady {
		items = append(items, wire.Component{
			Type:   wire.ComponentButton,
			Title:  "收起初始化向导",
			Action: &wire.Action{ID: "toggle_setup"},
		})
	}

	return &wire.Section{
		Title:  "快速上手 · 3 步接入飞书",
		Icon:   sectionIcon(r, "plug"),
		Footer: "配置完成后本向导自动收起；后续随时可在下方运维区重新展开修改。",
		Items:  items,
	}
}

func (a *app) handleSetupSaveBots(ctx context.Context, cfg studioConfig, values map[string]string) (string, error) {
	domain := strings.TrimSpace(values["setup_domain"])
	if domain != "feishu.cn" && domain != "larksuite.com" {
		domain = "larksuite.com"
	}
	cmdAppID := strings.TrimSpace(values["setup_cmd_app_id"])
	cmdSecret := strings.TrimSpace(values["setup_cmd_secret"])
	ownerOpenID := strings.TrimSpace(values["setup_owner_open_id"])
	digAppID := strings.TrimSpace(values["setup_dig_app_id"])
	digSecret := strings.TrimSpace(values["setup_dig_secret"])

	if cmdAppID == "" {
		return "", errors.New("请填写指挥 Bot App ID（形如 cli_xxxx）")
	}
	if digAppID != "" && strings.EqualFold(cmdAppID, digAppID) {
		return "", errors.New("指挥 Bot 与日报 Bot 不能共用同一个 App ID；单 Bot 模式请将日报 Bot 留空")
	}

	cmdBotName := cfg.CommandBot.BotName
	cmdBotOpenID := ""
	if cmdSecret != "" {
		var vResp studioBotVerifyResp
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/bots/verify", map[string]any{
			"domain":     domain,
			"app_id":     cmdAppID,
			"app_secret": cmdSecret,
		}, &vResp); err != nil {
			return "", fmt.Errorf("校验指挥 Bot 失败：%w", err)
		}
		if !vResp.OK {
			return "", fmt.Errorf("指挥 Bot 凭据校验未通过：%s", nonEmpty(vResp.Error, "请核对 App ID / App Secret 与平台版本"))
		}
		if vResp.BotName != "" {
			cmdBotName = vResp.BotName
		}
		cmdBotOpenID = vResp.BotOpenID
	}

	digEnabled := digAppID != ""
	digBotName := cfg.DigestBot.BotName
	digBotOpenID := ""
	if digEnabled && digSecret != "" {
		var vResp studioBotVerifyResp
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/bots/verify", map[string]any{
			"domain":     domain,
			"app_id":     digAppID,
			"app_secret": digSecret,
		}, &vResp); err != nil {
			return "", fmt.Errorf("校验日报 Bot 失败：%w", err)
		}
		if !vResp.OK {
			return "", fmt.Errorf("日报 Bot 凭据校验未通过：%s", nonEmpty(vResp.Error, "请核对 App ID / App Secret"))
		}
		if vResp.BotName != "" {
			digBotName = vResp.BotName
		}
		digBotOpenID = vResp.BotOpenID
	}

	cmdProfile := nonEmpty(cfg.CommandBot.Profile, "command-bot")
	digProfile := nonEmpty(cfg.DigestBot.Profile, "digest-bot")
	payload := map[string]any{
		"command_bot": map[string]any{
			"enabled":     true,
			"app_id":      cmdAppID,
			"profile":     cmdProfile,
			"domain":      domain,
			"bot_name":    cmdBotName,
			"bot_open_id": cmdBotOpenID,
		},
		"digest_bot": map[string]any{
			"enabled":     digEnabled,
			"app_id":      digAppID,
			"profile":     digProfile,
			"domain":      domain,
			"bot_name":    digBotName,
			"bot_open_id": digBotOpenID,
		},
		"command_bot_secret": cmdSecret,
		"digest_bot_secret":  digSecret,
		"owner_open_id":      ownerOpenID,
		"sync_lark_cli":      true,
	}
	var saveResp struct {
		OK           bool     `json:"ok"`
		Error        string   `json:"error"`
		CLISyncNotes []string `json:"cli_sync_notes"`
	}
	if err := a.callStudioAPI(ctx, http.MethodPost, "/api/bots/save", payload, &saveResp); err != nil {
		return "", fmt.Errorf("保存 Bot 配置失败：%w", err)
	}
	if !saveResp.OK {
		return "", errors.New(nonEmpty(saveResp.Error, "保存 Bot 配置失败"))
	}
	modeNote := "单 Bot 模式"
	if digEnabled {
		modeNote = "双 Bot 分轨模式"
	}
	msg := fmt.Sprintf("已保存飞书机器人配置（%s · 密钥已加密入库）", modeNote)
	if len(saveResp.CLISyncNotes) > 0 {
		msg += " · " + strings.Join(saveResp.CLISyncNotes, "；")
	}
	return msg, nil
}

func parseKBRolesChoice(choice string) []string {
	switch strings.TrimSpace(choice) {
	case "dev":
		return []string{"main", "worker"}
	case "main":
		return []string{"main"}
	default:
		return []string{"main", "worker", "digest", "observer"}
	}
}

func (a *app) handleKBAddSource(ctx context.Context, values map[string]string) (string, error) {
	rawURL := strings.TrimSpace(values["kb_add_url"])
	title := strings.TrimSpace(values["kb_add_title"])
	roles := parseKBRolesChoice(values["kb_add_roles"])
	if rawURL == "" {
		return "", errors.New("请先粘贴飞书 Wiki / Docx / 文件夹链接")
	}
	var parsed struct {
		OK     bool    `json:"ok"`
		Error  string  `json:"error"`
		Source kbEntry `json:"source"`
	}
	if err := a.callStudioAPI(ctx, http.MethodPost, "/api/kb/parse-link", map[string]any{
		"url":   rawURL,
		"title": title,
		"roles": roles,
	}, &parsed); err != nil {
		return "", fmt.Errorf("解析飞书链接失败：%w", err)
	}
	if !parsed.OK {
		return "", errors.New(nonEmpty(parsed.Error, "链接解析失败，请检查是否为有效飞书文档/知识库地址"))
	}

	var listResp struct {
		OK    bool      `json:"ok"`
		Items []kbEntry `json:"items"`
	}
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/kb", nil, &listResp); err != nil {
		return "", fmt.Errorf("读取已有知识源失败：%w", err)
	}
	items := make([]kbEntry, 0, len(listResp.Items)+1)
	replaced := false
	for _, it := range listResp.Items {
		if (parsed.Source.Token != "" && it.Token == parsed.Source.Token && it.Type == parsed.Source.Type) ||
			(parsed.Source.ID != "" && it.ID == parsed.Source.ID) {
			items = append(items, parsed.Source)
			replaced = true
			continue
		}
		items = append(items, it)
	}
	if !replaced {
		items = append(items, parsed.Source)
	}

	var saveResp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := a.callStudioAPI(ctx, http.MethodPost, "/api/kb/save", map[string]any{"items": items}, &saveResp); err != nil {
		return "", fmt.Errorf("保存知识源失败：%w", err)
	}
	if !saveResp.OK {
		return "", errors.New(nonEmpty(saveResp.Error, "保存知识源失败"))
	}
	return fmt.Sprintf("已添加知识源「%s」（%s），点击「立即同步飞书云端知识库」即可生效", nonEmpty(parsed.Source.Title, parsed.Source.Token), parsed.Source.Type), nil
}

func (a *app) handleKBDeleteSource(ctx context.Context, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("缺少知识源 ID")
	}
	var listResp struct {
		OK    bool      `json:"ok"`
		Items []kbEntry `json:"items"`
	}
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/kb", nil, &listResp); err != nil {
		return "", fmt.Errorf("读取知识源失败：%w", err)
	}
	kept := make([]kbEntry, 0, len(listResp.Items))
	removedTitle := ""
	for _, it := range listResp.Items {
		if it.ID == id {
			removedTitle = nonEmpty(it.Title, it.ID)
			continue
		}
		kept = append(kept, it)
	}
	if removedTitle == "" {
		return "", errors.New("未找到该知识源")
	}
	var saveResp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := a.callStudioAPI(ctx, http.MethodPost, "/api/kb/save", map[string]any{"items": kept}, &saveResp); err != nil {
		return "", fmt.Errorf("删除知识源失败：%w", err)
	}
	if !saveResp.OK {
		return "", errors.New(nonEmpty(saveResp.Error, "删除知识源失败"))
	}
	return "已移除知识源「" + removedTitle + "」", nil
}
