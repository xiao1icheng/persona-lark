// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

// SidebarSetupReport summarizes dynamically discovered Persona Hub port, extension install status,
// and the ready-to-open Lark/Feishu desktop client sidebar AppLink.
type SidebarSetupReport struct {
	HubURL                  string   `json:"hub_url"`
	HubSource               string   `json:"hub_source"`
	HubOnline               bool     `json:"hub_online"`
	PersonaInstalled        bool     `json:"persona_installed"`
	PersonadPath            string   `json:"personad_path,omitempty"`
	PublicURL               string   `json:"public_url,omitempty"`
	ExtensionDir            string   `json:"extension_dir,omitempty"`
	LarkStudioInstalled     bool     `json:"lark_studio_installed"`
	LarkStudioAction        string   `json:"lark_studio_action,omitempty"` // installed | upgraded | already_running | skipped | failed
	FeishuSidebarConfigured bool     `json:"feishu_sidebar_configured"`
	Domain                  string   `json:"domain"`
	LarkSidebarAppLink      string   `json:"lark_sidebar_applink"`
	NextSteps               []string `json:"next_steps"`
	Message                 string   `json:"message,omitempty"`
}

func runSetupSidebar(args []string) {
	if err := runSetupSidebarWithIO(context.Background(), args, os.Stdout); err != nil {
		fatalf("%v", err)
	}
}

func findBundledExtensionDir(explicitDir, studioHome string) string {
	candidates := []string{}
	if strings.TrimSpace(explicitDir) != "" {
		candidates = append(candidates, config.ExpandHome(explicitDir))
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "extensions", "lark-studio"),
			filepath.Join(exeDir, "..", "Resources", "extensions", "lark-studio"),
			filepath.Join(exeDir, "..", "extensions", "lark-studio"),
		)
	}
	if studioHome != "" {
		candidates = append(candidates, filepath.Join(studioHome, "extensions", "lark-studio"))
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		candidates = append(candidates, filepath.Join(cwd, "extensions", "lark-studio"))
	}
	for _, c := range candidates {
		c = filepath.Clean(c)
		if fi, err := os.Stat(filepath.Join(c, "persona-extension.json")); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

func runPersonadCmd(ctx context.Context, personad string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, personad, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func runSetupSidebarWithIO(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("setup-sidebar", flag.ContinueOnError)
	fs.SetOutput(out)
	home := fs.String("home", "", "Persona Lark 数据目录（默认 ~/.persona-lark，兼容 ~/.persona-lark-studio）")
	extDirFlag := fs.String("extension-dir", "", "可选：指定内置 extensions/lark-studio 扩展目录")
	domainFlag := fs.String("domain", "", "飞书/Lark 平台域名（larksuite.com 或 feishu.cn，留空自动读配置）")
	hubURLFlag := fs.String("hub-url", "", "可选：显式指定 Persona Hub 地址（默认自动从 hub.json 动态发现，不写死 18660）")
	statusOnly := fs.Bool("status", false, "仅探测 Persona 动态端口、侧边栏扩展状态与 AppLink，不执行安装写入")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, _, st := loadCore(*home)
	configuredURL := cfg.PersonaURL
	if strings.TrimSpace(*hubURLFlag) != "" {
		configuredURL = strings.TrimSpace(*hubURLFlag)
	}
	disc := persona.ProbeHub(ctx, cfg.PersonaHome, configuredURL)

	domain := strings.TrimSpace(*domainFlag)
	if domain == "" {
		domain = strings.TrimSpace(cfg.CommandBot.Domain)
	}
	if domain != "feishu.cn" && domain != "larksuite.com" {
		domain = "larksuite.com"
	}

	// If hub.json or active probe resolved a non-default port, persist it into config.json when cfg still holds default.
	if !*statusOnly && disc.URL != "" && (strings.TrimSpace(cfg.PersonaURL) == "" || strings.TrimRight(cfg.PersonaURL, "/") == persona.DefaultHubURL) && disc.URL != strings.TrimRight(cfg.PersonaURL, "/") {
		cfg.PersonaURL = disc.URL
		_, _ = config.Save(cfg)
	}

	extDir := findBundledExtensionDir(*extDirFlag, cfg.StudioHome)
	rep := SidebarSetupReport{
		HubURL:             disc.URL,
		HubSource:          disc.Source,
		HubOnline:          disc.Online,
		PersonaInstalled:   disc.Installed,
		PersonadPath:       disc.PersonadPath,
		PublicURL:          disc.PublicURL,
		ExtensionDir:       extDir,
		Domain:             domain,
		LarkSidebarAppLink: persona.LarkSidebarAppLink(domain, disc.URL),
	}

	if disc.PersonadPath != "" {
		listOut, listErr := runPersonadCmd(ctx, disc.PersonadPath, "extension", "list")
		hasLarkStudio := listErr == nil && strings.Contains(listOut, "lark-studio")
		hasFeishuSidebar := listErr == nil && strings.Contains(listOut, "feishu-sidebar")
		rep.LarkStudioInstalled = hasLarkStudio

		if !*statusOnly && disc.Online {
			if extDir != "" {
				var err error
				var cmdOut string
				if hasLarkStudio {
					cmdOut, err = runPersonadCmd(ctx, disc.PersonadPath, "extension", "upgrade", "lark-studio", "dir:"+extDir, "--yes")
					if err == nil {
						rep.LarkStudioAction = "upgraded"
					} else if strings.Contains(strings.ToLower(cmdOut), "same version") || strings.Contains(strings.ToLower(cmdOut), "already") {
						rep.LarkStudioAction = "already_running"
						err = nil
					}
				} else {
					cmdOut, err = runPersonadCmd(ctx, disc.PersonadPath, "extension", "install", "dir:"+extDir, "--yes")
					if err == nil {
						rep.LarkStudioAction = "installed"
						rep.LarkStudioInstalled = true
					}
				}
				if err != nil {
					rep.LarkStudioAction = "failed: " + redact.Text(cmdOut)
				} else {
					_, _ = runPersonadCmd(ctx, disc.PersonadPath, "extension", "enable", "lark-studio")
				}
			} else if hasLarkStudio {
				rep.LarkStudioAction = "already_running"
				_, _ = runPersonadCmd(ctx, disc.PersonadPath, "extension", "enable", "lark-studio")
			} else {
				rep.LarkStudioAction = "skipped"
			}

			// Configure feishu-sidebar if installed so Persona web UI can also live inside desktop Lark left bar.
			if hasFeishuSidebar && disc.URL != "" {
				targetURL := disc.URL
				if !strings.HasSuffix(targetURL, "/") {
					targetURL += "/"
				}
				if _, cfgErr := runPersonadCmd(ctx, disc.PersonadPath, "extension", "config", "feishu-sidebar", "hub_url="+targetURL); cfgErr == nil {
					_, _ = runPersonadCmd(ctx, disc.PersonadPath, "extension", "enable", "feishu-sidebar")
					rep.FeishuSidebarConfigured = true
				}
			}
		} else if hasLarkStudio {
			rep.LarkStudioAction = "already_running"
		}
	}

	if rep.HubOnline {
		rep.NextSteps = append(rep.NextSteps,
			fmt.Sprintf("1. 浏览器免密打开 Persona 控制台：运行 `persona-lark persona-login --target browser --open`（目标：%s，左侧边栏进入「飞书协同」）", rep.HubURL),
			"2. Lark/飞书左侧栏免密打开 Persona：运行 `persona-lark persona-login --target lark --open`（一次性安全换票，零凭据经过外网）",
			"3. 若页面弹出「连接到 Persona」登录框：运行 `persona-lark persona-login --target copy` 复制本机专属登录链接粘贴（切勿把下方 applink.larksuite.com / applink.feishu.cn 链接粘贴进登录框）",
		)
		rep.Message = fmt.Sprintf("已探测到在线 Persona 基座（%s，来源：%s）", rep.HubURL, rep.HubSource)
	} else if rep.PersonaInstalled {
		rep.NextSteps = append(rep.NextSteps,
			fmt.Sprintf("1. 检测到本机已安装 Persona，但服务当前未运行（配置地址：%s）；请先启动 Persona 后再打开该地址", rep.HubURL),
			"2. 若只需在飞书/Lark 里使用（无需 Persona 网页侧边栏），可直接在桌面管家或执行 `persona-lark init` 完成模型与机器人配置",
		)
		rep.Message = fmt.Sprintf("已检测到 Persona 安装但服务未启动（目标地址：%s）", rep.HubURL)
	} else {
		rep.NextSteps = append(rep.NextSteps,
			"1. 当前机器未安装 Persona 基座：可以直接在独立轻量模式下使用（配置 AI 模型 + 绑定飞书机器人即可在飞书中使用）",
			fmt.Sprintf("2. 如需在浏览器与 Lark 客户端左侧栏使用完整图形工作台，安装并启动 Persona 后打开其控制台地址（默认探测 %s）", rep.HubURL),
		)
		rep.Message = "未检测到本机 Persona 基座（可先走独立轻量模式）"
	}

	if !*statusOnly {
		_ = st.AddAudit("setup_sidebar", fmt.Sprintf("侧边栏与端口探测完成（hub=%s online=%v ext=%s）", rep.HubURL, rep.HubOnline, rep.LarkStudioAction))
	}

	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Fprintln(out, rep.Message)
	fmt.Fprintf(out, "Persona 地址：%s（来源：%s · 在线：%v）\n", rep.HubURL, rep.HubSource, rep.HubOnline)
	if rep.LarkStudioAction != "" {
		fmt.Fprintf(out, "Persona 侧边栏扩展（飞书协同）：%s\n", rep.LarkStudioAction)
	}
	fmt.Fprintf(out, "Lark/飞书 客户端左侧栏入口链接（仅用于唤起左侧栏，勿粘贴进 Persona 登录框）：%s\n", rep.LarkSidebarAppLink)
	for _, s := range rep.NextSteps {
		fmt.Fprintln(out, "  "+s)
	}
	return nil
}
