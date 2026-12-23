// Author: xiaolicheng
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/studio"
)

// PersonaLoginReport summarizes the resolved Persona auto-login or safe Lark handoff result.
type PersonaLoginReport struct {
	OK          bool   `json:"ok"`
	Target      string `json:"target"` // browser | lark | copy
	Mode        string `json:"mode"`   // auto_login | studio_handoff | temp_handoff | fallback_bare | unavailable
	HubURL      string `json:"hub_url"`
	HubOnline   bool   `json:"hub_online"`
	AutoLogin   bool   `json:"auto_login"`
	OpenURL     string `json:"open_url,omitempty"`
	LoginURL    string `json:"login_url,omitempty"`
	AppLink     string `json:"applink,omitempty"`
	DeviceID    string `json:"device_id,omitempty"`
	Opened      bool   `json:"opened,omitempty"`
	Message     string `json:"message,omitempty"`
	FallbackTip string `json:"fallback_tip,omitempty"`
}

const personaLoginFallbackGuide = "如浏览器或 Lark 内置浏览器弹出「连接到 Persona」登录框，请按以下任一方式登录（切勿粘贴 applink.larksuite.com 链接）：" +
	"\n  1. 本机部署的 Persona：在 Persona Lark 桌面管家点「复制 Persona 专属登录链接」，或运行 `persona-lark persona-login --target copy` 生成专属链接并粘贴；" +
	"\n  2. 他人/远程部署的 Persona：在已登录设备上打开「设置 › 设备 › 连接新设备 › 浏览器」点「拷贝登录链接」后粘贴。"

type personaLoginDeps struct {
	openURL         func(rawURL string) error
	createHandoff   func(ctx context.Context, studioHome, target, deviceName, domain string) (*studio.PersonaHandoffResponse, bool, error)
	issueWebURL     func(ctx context.Context, personaHome, hubURL, deviceName string) (loginURL, deviceID string, err error)
	probeHub        func(ctx context.Context, personaHome, configuredURL string) persona.HubDiscovery
	resolveHubToken func(personaHome string) (string, error)
}

func defaultPersonaLoginDeps() personaLoginDeps {
	return personaLoginDeps{
		openURL: openSystemURL,
		createHandoff: func(ctx context.Context, studioHome, target, deviceName, domain string) (*studio.PersonaHandoffResponse, bool, error) {
			return studio.NewLocalRuntimeClient(studioHome).CreatePersonaHandoff(ctx, target, deviceName, domain)
		},
		issueWebURL: func(ctx context.Context, personaHome, hubURL, deviceName string) (string, string, error) {
			tok, err := persona.ResolveHubToken(personaHome)
			if err != nil {
				return "", "", err
			}
			cli, err := persona.NewClient(hubURL, tok)
			if err != nil {
				return "", "", err
			}
			issued, err := cli.IssueWebToken(ctx, deviceName)
			if err != nil {
				return "", "", err
			}
			loginURL, err := persona.BuildAutoLoginURL(hubURL, issued.Token)
			if err != nil {
				return "", "", err
			}
			return loginURL, issued.ID, nil
		},
		probeHub:        persona.ProbeHub,
		resolveHubToken: persona.ResolveHubToken,
	}
}

func openSystemURL(rawURL string) error {
	target := strings.TrimSpace(rawURL)
	if target == "" {
		return errors.New("打开地址为空")
	}
	switch runtime.GOOS {
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "open", target).Run()
	case "windows":
		cmd := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", target)
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	default:
		cmd := exec.Command("xdg-open", target)
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	}
}

func runPersonaLogin(args []string) {
	if err := runPersonaLoginWithIO(context.Background(), args, os.Stdout, defaultPersonaLoginDeps()); err != nil {
		fatalf("%v", err)
	}
}

func runPersonaLoginWithIO(ctx context.Context, args []string, out io.Writer, deps personaLoginDeps) error {
	fs := flag.NewFlagSet("persona-login", flag.ContinueOnError)
	fs.SetOutput(out)
	home := fs.String("home", "", "Persona Lark 数据目录（默认 ~/.persona-lark，兼容 ~/.persona-lark-studio）")
	targetFlag := fs.String("target", "browser", "目标模式：browser（浏览器免密直登）| lark（Lark 左侧栏安全免密直登）| copy（生成单行专属登录链接供粘贴）")
	domainFlag := fs.String("domain", "", "飞书/Lark 域名（larksuite.com 或 feishu.cn，留空读配置）")
	hubURLFlag := fs.String("hub-url", "", "可选：显式指定 Persona Hub 地址（默认按 hub.json 动态探测）")
	deviceNameFlag := fs.String("device-name", "", "可选：在 Persona「设置 › 设备」中显示的设备名")
	doOpen := fs.Bool("open", false, "自动拉起默认浏览器或桌面端 Lark / 飞书客户端")
	timeoutSec := fs.Int("timeout", 90, "仅 --target lark 且后台未启动时，本地一次性安全跳转服务的最长等待秒数")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出")
	if err := fs.Parse(args); err != nil {
		return err
	}

	target := strings.ToLower(strings.TrimSpace(*targetFlag))
	if target != "browser" && target != "lark" && target != "copy" {
		return fmt.Errorf("不支持的 --target 值：%s（可选 browser | lark | copy）", target)
	}

	cfg, _, st := loadCore(*home)
	configuredURL := cfg.PersonaURL
	if strings.TrimSpace(*hubURLFlag) != "" {
		configuredURL = strings.TrimSpace(*hubURLFlag)
	}
	disc := deps.probeHub(ctx, cfg.PersonaHome, configuredURL)

	domain := strings.TrimSpace(*domainFlag)
	if domain == "" {
		domain = strings.TrimSpace(cfg.CommandBot.Domain)
	}
	if domain != "feishu.cn" && domain != "larksuite.com" {
		domain = "larksuite.com"
	}

	devName := strings.TrimSpace(*deviceNameFlag)
	if devName == "" {
		switch target {
		case "lark":
			devName = "Persona Lark · Lark 侧边栏"
		case "copy":
			devName = "Persona Lark · 登录链接"
		default:
			devName = "Persona Lark · 浏览器"
		}
	}

	rep := PersonaLoginReport{
		Target:    target,
		HubURL:    disc.URL,
		HubOnline: disc.Online,
	}

	if !disc.Online {
		rep.OK = false
		rep.Mode = "unavailable"
		rep.Message = fmt.Sprintf("未检测到在线的 Persona 基座（探测地址：%s），请先启动 Persona 后重试。", disc.URL)
		rep.FallbackTip = personaLoginFallbackGuide
		return emitPersonaLoginReport(out, rep, *asJSON, true)
	}

	switch target {
	case "copy":
		loginURL, devID, err := deps.issueWebURL(ctx, cfg.PersonaHome, disc.URL, devName)
		if err != nil {
			rep.OK = false
			rep.Mode = "unavailable"
			rep.Message = "未能生成本机 Persona 专属登录链接：" + redact.Text(err.Error())
			rep.FallbackTip = personaLoginFallbackGuide
			return emitPersonaLoginReport(out, rep, *asJSON, true)
		}
		rep.OK = true
		rep.Mode = "auto_login"
		rep.AutoLogin = true
		rep.LoginURL = loginURL
		rep.OpenURL = loginURL
		rep.DeviceID = devID
		rep.Message = "已生成本机 Persona 专属登录链接（可在 Persona「设置 › 设备」随时撤销）"
		// Audit without ever logging the token value.
		_ = st.AddAudit("persona_login", "已签发本机 Persona 专属登录链接（target=copy）")
		if *asJSON {
			return emitPersonaLoginReport(out, rep, true, false)
		}
		// Copy mode writes strictly one clean URL line to stdout so pbcopy/Clipboard captures only the link.
		_, err = fmt.Fprintln(out, loginURL)
		return err

	case "browser":
		loginURL, devID, err := deps.issueWebURL(ctx, cfg.PersonaHome, disc.URL, devName)
		if err == nil {
			rep.OK = true
			rep.Mode = "auto_login"
			rep.AutoLogin = true
			rep.LoginURL = loginURL
			rep.OpenURL = loginURL
			rep.DeviceID = devID
			rep.Message = "已签发本机浏览器专属凭据，打开即自动登录 Persona（无需手动粘贴登录链接）"
			_ = st.AddAudit("persona_login", "已签发本机 Persona 浏览器自动登录凭据（target=browser）")
		} else {
			// Remote hub or missing hub.json: gracefully fall back to clean hub URL with clear guide.
			rep.OK = true
			rep.Mode = "fallback_bare"
			rep.AutoLogin = false
			rep.OpenURL = strings.TrimRight(disc.URL, "/") + "/"
			rep.Message = "未能自动换票（" + redact.Text(err.Error()) + "），将打开 Persona 主页，请按提示粘贴登录链接"
			rep.FallbackTip = personaLoginFallbackGuide
		}
		if *doOpen && rep.OpenURL != "" {
			if err := deps.openURL(rep.OpenURL); err != nil {
				rep.OK = false
				rep.LoginURL = ""
				rep.OpenURL = ""
				rep.Message = "自动唤起浏览器失败：" + redact.Text(err.Error())
				return emitPersonaLoginReport(out, rep, *asJSON, true)
			}
			rep.Opened = true
		}
		return emitPersonaLoginReport(out, rep, *asJSON, false)

	case "lark":
		return handlePersonaLoginLark(ctx, out, cfg, st, disc, domain, devName, *doOpen, *timeoutSec, *asJSON, deps)
	}
	return nil
}

func handlePersonaLoginLark(
	ctx context.Context,
	out io.Writer,
	cfg *config.Config,
	st interface{ AddAudit(action, detail string) error },
	disc persona.HubDiscovery,
	domain, devName string,
	doOpen bool,
	timeoutSec int,
	asJSON bool,
	deps personaLoginDeps,
) error {
	rep := PersonaLoginReport{
		Target:    "lark",
		HubURL:    disc.URL,
		HubOnline: disc.Online,
	}

	// 1. Prefer the already-running local Studio daemon (zero extra port, instant non-blocking return).
	if hResp, running, err := deps.createHandoff(ctx, cfg.StudioHome, "lark", devName, domain); running {
		if err == nil && hResp != nil && strings.TrimSpace(hResp.AppLink) != "" {
			rep.OK = true
			rep.Mode = "studio_handoff"
			rep.AutoLogin = true
			rep.AppLink = hResp.AppLink
			rep.OpenURL = hResp.AppLink
			rep.Message = "已通过本地安全一次性通道生成 Lark 左侧栏免密直登链接（零凭据经过外网）"
			_ = st.AddAudit("persona_login", "已签发 Lark 左侧栏一次性安全直登票据（mode=studio_handoff）")
			if doOpen {
				if openErr := deps.openURL(rep.AppLink); openErr != nil {
					rep.OK = false
					rep.Message = "唤起 Lark / 飞书客户端失败：" + redact.Text(openErr.Error())
					return emitPersonaLoginReport(out, rep, asJSON, true)
				}
				rep.Opened = true
			}
			return emitPersonaLoginReport(out, rep, asJSON, false)
		}
		// Studio is running but couldn't issue handoff (e.g. remote hub without local hub.json): fall back cleanly.
		bareLink := persona.LarkSidebarAppLink(domain, disc.URL)
		rep.OK = true
		rep.Mode = "fallback_bare"
		rep.AutoLogin = false
		rep.AppLink = bareLink
		rep.OpenURL = bareLink
		if err != nil {
			rep.Message = "未能启用自动免密直登（" + redact.Text(err.Error()) + "），已回落至普通 Lark 左侧栏入口"
		} else {
			rep.Message = "已生成普通 Lark 左侧栏入口"
		}
		rep.FallbackTip = personaLoginFallbackGuide
		if doOpen {
			if openErr := deps.openURL(bareLink); openErr != nil {
				rep.OK = false
				rep.Message = "唤起 Lark / 飞书客户端失败：" + redact.Text(openErr.Error())
				return emitPersonaLoginReport(out, rep, asJSON, true)
			}
			rep.Opened = true
		}
		return emitPersonaLoginReport(out, rep, asJSON, false)
	}

	// 2. Local Studio is NOT running yet (e.g. brand-new install before starting background daemons).
	// If local hub.json exists and --open is requested, spin up an ephemeral single-use 127.0.0.1 handoff
	// listener so Lark's embedded browser still signs in seamlessly with zero credentials sent to applink.
	_, tokErr := deps.resolveHubToken(cfg.PersonaHome)
	if tokErr == nil && doOpen {
		waitDur := time.Duration(timeoutSec) * time.Second
		if waitDur < 5*time.Second {
			waitDur = 5 * time.Second
		}
		if waitDur > 5*time.Minute {
			waitDur = 5 * time.Minute
		}
		appLink, exchanged, runErr := runTempLocalPersonaHandoff(ctx, cfg.PersonaHome, disc.URL, domain, devName, waitDur, deps)
		if runErr == nil {
			rep.OK = true
			rep.Mode = "temp_handoff"
			rep.AutoLogin = true
			rep.AppLink = appLink
			rep.OpenURL = appLink
			rep.Opened = true
			if exchanged {
				rep.Message = "已通过本机临时安全通道完成 Lark 左侧栏免密直登（一次性通道已自动关闭）"
				_ = st.AddAudit("persona_login", "已完成 Lark 左侧栏临时一次性免密直登（mode=temp_handoff）")
			} else {
				rep.Message = "已唤起 Lark 左侧栏，但等待超时未收到页面跳转（一次性通道已安全关闭）"
				rep.FallbackTip = personaLoginFallbackGuide
			}
			return emitPersonaLoginReport(out, rep, asJSON, false)
		}
	}

	// 3. Fallback when Studio isn't running and not opening interactively, or connecting to a remote Hub.
	bareLink := persona.LarkSidebarAppLink(domain, disc.URL)
	rep.OK = true
	rep.Mode = "fallback_bare"
	rep.AutoLogin = false
	rep.AppLink = bareLink
	rep.OpenURL = bareLink
	if tokErr != nil {
		rep.Message = "未检测到本机 ~/.persona/hub.json 令牌，已生成普通 Lark 左侧栏入口"
	} else {
		rep.Message = "本地后台尚未运行，已生成普通 Lark 左侧栏入口；加 --open 或先启动后台即可自动免密直登"
	}
	rep.FallbackTip = personaLoginFallbackGuide
	if doOpen {
		if openErr := deps.openURL(bareLink); openErr != nil {
			rep.OK = false
			rep.Message = "唤起 Lark / 飞书客户端失败：" + redact.Text(openErr.Error())
			return emitPersonaLoginReport(out, rep, asJSON, true)
		}
		rep.Opened = true
	}
	return emitPersonaLoginReport(out, rep, asJSON, false)
}

// runTempLocalPersonaHandoff binds a short-lived 127.0.0.1:0 HTTP listener with a single random nonce,
// launches the Lark AppLink pointing at that local listener, serves one GET exchange (issuing a fresh
// revocable jd_ web token and redirecting 302 to http://127.0.0.1:<hub_port>/#token=jd_...), then exits.
func runTempLocalPersonaHandoff(
	ctx context.Context,
	personaHome, hubURL, domain, deviceName string,
	timeout time.Duration,
	deps personaLoginDeps,
) (appLink string, exchanged bool, err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", false, err
	}
	nonceBytes := make([]byte, 24)
	if _, err := rand.Read(nonceBytes); err != nil {
		_ = ln.Close()
		return "", false, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	handoffURL := "http://" + ln.Addr().String() + "/open-persona?nonce=" + nonce
	appLink = persona.LarkSidebarAppLink(domain, handoffURL)

	var mu sync.Mutex
	consumed := false
	doneCh := make(chan struct{}, 1)
	bareHub := strings.TrimRight(hubURL, "/") + "/"

	mux := http.NewServeMux()
	mux.HandleFunc("/open-persona", func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, splitErr := net.SplitHostPort(host); splitErr == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Referrer-Policy", "no-referrer")

		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		got := strings.TrimSpace(r.URL.Query().Get("nonce"))
		mu.Lock()
		ok := !consumed && got == nonce
		if ok {
			consumed = true
		}
		mu.Unlock()

		if !ok {
			http.Redirect(w, r, bareHub, http.StatusFound)
			return
		}
		loginURL, _, issueErr := deps.issueWebURL(r.Context(), personaHome, hubURL, deviceName)
		if issueErr != nil || loginURL == "" {
			http.Redirect(w, r, bareHub, http.StatusFound)
		} else {
			http.Redirect(w, r, loginURL, http.StatusFound)
		}
		select {
		case doneCh <- struct{}{}:
		default:
		}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if openErr := deps.openURL(appLink); openErr != nil {
		return "", false, openErr
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-doneCh:
		// Give Lark WebView a short beat to read the 302 Location header before closing the socket.
		time.Sleep(1200 * time.Millisecond)
		return appLink, true, nil
	case <-timer.C:
		return appLink, false, nil
	case <-ctx.Done():
		return appLink, false, ctx.Err()
	}
}

func emitPersonaLoginReport(out io.Writer, rep PersonaLoginReport, asJSON bool, isErr bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
		if isErr {
			return errors.New(rep.Message)
		}
		return nil
	}
	if rep.Message != "" {
		fmt.Fprintln(out, rep.Message)
	}
	if rep.Target == "browser" && rep.LoginURL != "" && !rep.Opened && !isErr {
		fmt.Fprintf(out, "Persona 专属登录链接（含一次性打开凭据，请勿分享他人）：%s\n", rep.LoginURL)
	}
	if rep.Target == "lark" && rep.AppLink != "" && !rep.Opened {
		fmt.Fprintf(out, "Lark 左侧栏入口链接：%s\n", rep.AppLink)
	}
	if rep.FallbackTip != "" {
		fmt.Fprintln(out, rep.FallbackTip)
	}
	if isErr {
		return errors.New(rep.Message)
	}
	return nil
}
