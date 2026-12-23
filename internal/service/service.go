package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

const (
	MacBridgeLabel   = "com.persona-lark-studio.bridge"
	MacStudioLabel   = "com.persona-lark-studio.inbox"
	LinuxBridgeUnit  = "persona-lark-studio-bridge.service"
	LinuxStudioUnit  = "persona-lark-studio-api.service"
	WinBridgeTask    = "PersonaLarkStudioBridge"
	WinStudioTask    = "PersonaLarkStudioAPI"
	MacBackupLabel   = "com.persona-lark-studio.backup"
	LinuxBackupTimer = "persona-lark-studio-backup.timer"
)

// ServiceStatus describes one managed background daemon.
type ServiceStatus struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Role        string `json:"role"`
	Installed   bool   `json:"installed"`
	Running     bool   `json:"running"`
	PID         int    `json:"pid,omitempty"`
	Manager     string `json:"manager"` // launchd | systemd | builtin
	Description string `json:"description"`
}

// RenderMacPlist builds a launchd LaunchAgent plist for the bridge daemon (restarts on crash, drains cleanly on SIGTERM).
func RenderMacPlist(binPath, studioHome string) string {
	logDir := filepath.Join(studioHome, "logs")
	pathEnv := config.EnrichedPATH()
	if pathEnv == "" {
		pathEnv = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>bridge</string>
    <string>--home</string>
    <string>%s</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>%s</string>
    <key>PERSONA_LARK_STUDIO_HOME</key>
    <string>%s</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>Nice</key>
  <integer>10</integer>
  <key>ProcessType</key>
  <string>Background</string>
  <key>ExitTimeOut</key>
  <integer>130</integer>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, MacBridgeLabel, binPath, studioHome, pathEnv, studioHome,
		filepath.Join(logDir, "bridge.out.log"),
		filepath.Join(logDir, "bridge.err.log"))
}

// RenderSystemdUnit builds a Linux user systemd unit with KillSignal=SIGTERM and 130s drain timeout.
func RenderSystemdUnit(binPath, studioHome string) string {
	return fmt.Sprintf(`[Unit]
Description=Persona Lark Studio Dual-Bot Bridge
After=network-online.target

[Service]
Type=simple
ExecStart=%s bridge --home %s
Environment=PERSONA_LARK_STUDIO_HOME=%s
Restart=on-failure
RestartSec=5
Nice=10
KillSignal=SIGTERM
TimeoutStopSec=130

[Install]
WantedBy=default.target
`, binPath, studioHome, studioHome)
}

// RenderWindowsLauncherCmd builds the Windows cmd launcher with enriched PATH and log redirection.
func RenderWindowsLauncherCmd(binPath, studioHome string) string {
	logDir := filepath.Join(studioHome, "logs")
	return fmt.Sprintf("@echo off\r\nsetlocal\r\nif not exist \"%s\" mkdir \"%s\"\r\nset PERSONA_LARK_STUDIO_HOME=%s\r\n\"%s\" bridge --home \"%s\" >> \"%s\" 2>> \"%s\"\r\n",
		logDir, logDir, studioHome, binPath, studioHome,
		filepath.Join(logDir, "bridge.out.log"),
		filepath.Join(logDir, "bridge.err.log"))
}

// RenderWindowsHiddenVBS builds a zero-flash WSH wrapper so Windows schtasks runs the bridge silently without a black console window.
func RenderWindowsHiddenVBS(cmdPath string) string {
	escaped := strings.ReplaceAll(cmdPath, `"`, `""`)
	return fmt.Sprintf("Set WshShell = CreateObject(\"WScript.Shell\")\r\nWshShell.Run \"\"\"%s\"\"\", 0, False\r\n", escaped)
}

// Install registers and starts the native OS user daemon (launchd on macOS, systemd --user on Linux, hidden schtasks on Windows).
func Install(ctx context.Context, binPath, studioHome string) (string, error) {
	if err := os.MkdirAll(filepath.Join(studioHome, "logs"), 0o700); err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		dir := filepath.Join(home, "Library", "LaunchAgents")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		plistPath := filepath.Join(dir, MacBridgeLabel+".plist")
		content := RenderMacPlist(binPath, studioHome)
		if err := os.WriteFile(plistPath, []byte(content), 0o644); err != nil {
			return "", err
		}
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.CommandContext(ctx, "launchctl", "bootout", domain+"/"+MacBridgeLabel).Run()
		if out, err := exec.CommandContext(ctx, "launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
			return plistPath, fmt.Errorf("launchctl bootstrap 失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return plistPath, nil

	case "linux":
		dir := filepath.Join(home, ".config", "systemd", "user")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		unitPath := filepath.Join(dir, LinuxBridgeUnit)
		if err := os.WriteFile(unitPath, []byte(RenderSystemdUnit(binPath, studioHome)), 0o644); err != nil {
			return "", err
		}
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		if out, err := exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", LinuxBridgeUnit).CombinedOutput(); err != nil {
			return unitPath, fmt.Errorf("systemctl enable 失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return unitPath, nil
	case "windows":
		launcher := filepath.Join(studioHome, "start-bridge.cmd")
		vbsLauncher := filepath.Join(studioHome, "start-bridge.vbs")
		if err := os.WriteFile(launcher, []byte(RenderWindowsLauncherCmd(binPath, studioHome)), 0o600); err != nil {
			return "", err
		}
		if err := os.WriteFile(vbsLauncher, []byte(RenderWindowsHiddenVBS(launcher)), 0o600); err != nil {
			return "", err
		}
		_ = exec.CommandContext(ctx, "schtasks", "/Delete", "/TN", WinBridgeTask, "/F").Run()
		tr := fmt.Sprintf(`wscript.exe //B //NoLogo "%s"`, vbsLauncher)
		if out, err := exec.CommandContext(ctx, "schtasks", "/Create", "/TN", WinBridgeTask, "/TR", tr, "/SC", "ONLOGON", "/RL", "LIMITED", "/F").CombinedOutput(); err != nil {
			return vbsLauncher, fmt.Errorf("schtasks 注册失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		_ = exec.CommandContext(ctx, "schtasks", "/Run", "/TN", WinBridgeTask).Run()
		time.Sleep(500 * time.Millisecond)
		if readAlivePID(filepath.Join(studioHome, "bridge.pid")) == 0 {
			_ = exec.Command("wscript.exe", "//B", "//NoLogo", vbsLauncher).Start()
		}
		return vbsLauncher, nil
	default:
		return "", fmt.Errorf("当前系统 %s 暂未启用原生服务注册", runtime.GOOS)
	}
}

// RenderMacStudioPlist builds a launchd LaunchAgent plist for the local loopback Studio API daemon.
func RenderMacStudioPlist(binPath, studioHome, inboxProfile string) string {
	logDir := filepath.Join(studioHome, "logs")
	pathEnv := config.EnrichedPATH()
	if pathEnv == "" {
		pathEnv = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
	}
	extraEnv := ""
	if strings.TrimSpace(inboxProfile) != "" {
		extraEnv = fmt.Sprintf("\n    <key>STUDIO_INBOX_PROFILE</key>\n    <string>%s</string>", strings.TrimSpace(inboxProfile))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>studio</string>
    <string>--home</string>
    <string>%s</string>
    <string>--port</string>
    <string>18770</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>%s</string>
    <key>PERSONA_LARK_STUDIO_HOME</key>
    <string>%s</string>%s
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>ThrottleInterval</key>
  <integer>30</integer>
  <key>Nice</key>
  <integer>10</integer>
  <key>ProcessType</key>
  <string>Background</string>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, MacStudioLabel, binPath, studioHome, pathEnv, studioHome, extraEnv,
		filepath.Join(logDir, "studio.out.log"),
		filepath.Join(logDir, "studio.err.log"))
}

// RenderSystemdStudioUnit builds a Linux user systemd unit for the local loopback Studio API daemon.
func RenderSystemdStudioUnit(binPath, studioHome, inboxProfile string) string {
	extraEnv := ""
	if strings.TrimSpace(inboxProfile) != "" {
		extraEnv = fmt.Sprintf("Environment=STUDIO_INBOX_PROFILE=%s\n", strings.TrimSpace(inboxProfile))
	}
	return fmt.Sprintf(`[Unit]
Description=Persona Lark Studio Local API Daemon
After=network-online.target

[Service]
Type=simple
ExecStart=%s studio --home %s --port 18770
Environment=PERSONA_LARK_STUDIO_HOME=%s
%sRestart=on-failure
RestartSec=5
Nice=10

[Install]
WantedBy=default.target
`, binPath, studioHome, studioHome, extraEnv)
}

// RenderWindowsStudioLauncherCmd builds the Windows cmd launcher for the local Studio API daemon.
func RenderWindowsStudioLauncherCmd(binPath, studioHome string) string {
	logDir := filepath.Join(studioHome, "logs")
	return fmt.Sprintf("@echo off\r\nsetlocal\r\nif not exist \"%s\" mkdir \"%s\"\r\nset PERSONA_LARK_STUDIO_HOME=%s\r\n\"%s\" studio --home \"%s\" --port 18770 >> \"%s\" 2>> \"%s\"\r\n",
		logDir, logDir, studioHome, binPath, studioHome,
		filepath.Join(logDir, "studio.out.log"),
		filepath.Join(logDir, "studio.err.log"))
}

// InstallStudio registers the local loopback Studio API daemon for auto-start without overwriting
// an existing customized user LaunchAgent/systemd unit.
func InstallStudio(ctx context.Context, binPath, studioHome, inboxProfile string) (string, error) {
	if err := os.MkdirAll(filepath.Join(studioHome, "logs"), 0o700); err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		dir := filepath.Join(home, "Library", "LaunchAgents")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		plistPath := filepath.Join(dir, MacStudioLabel+".plist")
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		if _, statErr := os.Stat(plistPath); statErr == nil {
			// Preserve existing user-customized inbox/studio plist; ensure it is loaded without clobbering.
			if exec.CommandContext(ctx, "launchctl", "print", domain+"/"+MacStudioLabel).Run() != nil {
				_ = exec.CommandContext(ctx, "launchctl", "bootstrap", domain, plistPath).Run()
			}
			return plistPath, nil
		}
		content := RenderMacStudioPlist(binPath, studioHome, inboxProfile)
		if err := os.WriteFile(plistPath, []byte(content), 0o600); err != nil {
			return "", err
		}
		if out, err := exec.CommandContext(ctx, "launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
			return plistPath, fmt.Errorf("launchctl bootstrap studio 失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return plistPath, nil
	case "linux":
		dir := filepath.Join(home, ".config", "systemd", "user")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		unitPath := filepath.Join(dir, LinuxStudioUnit)
		if _, statErr := os.Stat(unitPath); statErr != nil {
			if err := os.WriteFile(unitPath, []byte(RenderSystemdStudioUnit(binPath, studioHome, inboxProfile)), 0o644); err != nil {
				return "", err
			}
		}
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		if out, err := exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", LinuxStudioUnit).CombinedOutput(); err != nil {
			return unitPath, fmt.Errorf("systemctl enable studio 失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return unitPath, nil
	case "windows":
		launcher := filepath.Join(studioHome, "start-studio.cmd")
		vbsLauncher := filepath.Join(studioHome, "start-studio.vbs")
		if err := os.WriteFile(launcher, []byte(RenderWindowsStudioLauncherCmd(binPath, studioHome)), 0o600); err != nil {
			return "", err
		}
		if err := os.WriteFile(vbsLauncher, []byte(RenderWindowsHiddenVBS(launcher)), 0o600); err != nil {
			return "", err
		}
		_ = exec.CommandContext(ctx, "schtasks", "/Delete", "/TN", WinStudioTask, "/F").Run()
		tr := fmt.Sprintf(`wscript.exe //B //NoLogo "%s"`, vbsLauncher)
		if out, err := exec.CommandContext(ctx, "schtasks", "/Create", "/TN", WinStudioTask, "/TR", tr, "/SC", "ONLOGON", "/RL", "LIMITED", "/F").CombinedOutput(); err != nil {
			return vbsLauncher, fmt.Errorf("schtasks 注册 studio 失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		_ = exec.CommandContext(ctx, "schtasks", "/Run", "/TN", WinStudioTask).Run()
		time.Sleep(500 * time.Millisecond)
		if readStudioRuntimePID(studioHome) == 0 {
			_ = exec.Command("wscript.exe", "//B", "//NoLogo", vbsLauncher).Start()
		}
		return vbsLauncher, nil
	default:
		return "", fmt.Errorf("当前系统 %s 暂未启用原生服务注册", runtime.GOOS)
	}
}

// Uninstall stops and unregisters the user daemon while strictly preserving user data & config.
func Uninstall(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.CommandContext(ctx, "launchctl", "bootout", domain+"/"+MacBridgeLabel).Run()
		_ = os.Remove(filepath.Join(home, "Library", "LaunchAgents", MacBridgeLabel+".plist"))
		return nil
	case "linux":
		_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", LinuxBridgeUnit).Run()
		_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", LinuxStudioUnit).Run()
		_ = os.Remove(filepath.Join(home, ".config", "systemd", "user", LinuxBridgeUnit))
		_ = os.Remove(filepath.Join(home, ".config", "systemd", "user", LinuxStudioUnit))
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		return nil
	case "windows":
		_ = exec.CommandContext(ctx, "schtasks", "/End", "/TN", WinBridgeTask).Run()
		_ = exec.CommandContext(ctx, "schtasks", "/Delete", "/TN", WinBridgeTask, "/F").Run()
		_ = exec.CommandContext(ctx, "schtasks", "/End", "/TN", WinStudioTask).Run()
		_ = exec.CommandContext(ctx, "schtasks", "/Delete", "/TN", WinStudioTask, "/F").Run()
		studioHome := strings.TrimSpace(os.Getenv("PERSONA_LARK_STUDIO_HOME"))
		if studioHome == "" {
			studioHome = filepath.Join(home, ".persona-lark-studio")
		}
		_ = Stop(ctx, studioHome)
		_ = os.Remove(filepath.Join(studioHome, "start-bridge.vbs"))
		_ = os.Remove(filepath.Join(studioHome, "start-bridge.cmd"))
		_ = os.Remove(filepath.Join(studioHome, "start-studio.vbs"))
		_ = os.Remove(filepath.Join(studioHome, "start-studio.cmd"))
		return nil
	default:
		return nil
	}
}

// DaemonRuntimeSummary reports live running status of both background daemons (Bridge + Studio API).
type DaemonRuntimeSummary struct {
	StudioRunning bool   `json:"studio_running"`
	StudioPID     int    `json:"studio_pid,omitempty"`
	StudioURL     string `json:"studio_url,omitempty"`
	BridgeRunning bool   `json:"bridge_running"`
	BridgePID     int    `json:"bridge_pid,omitempty"`
}

func readStudioRuntime(studioHome string) (pid int, rawURL string) {
	b, err := os.ReadFile(filepath.Join(studioHome, "studio-runtime.json"))
	if err != nil {
		return 0, ""
	}
	var rt struct {
		URL string `json:"url"`
		PID int    `json:"pid"`
	}
	if json.Unmarshal(b, &rt) != nil || rt.PID <= 0 {
		return 0, ""
	}
	if !isPIDAlive(rt.PID) {
		return 0, ""
	}
	return rt.PID, strings.TrimSpace(rt.URL)
}

func readStudioRuntimePID(studioHome string) int {
	pid, _ := readStudioRuntime(studioHome)
	return pid
}

// RuntimeSummary returns the live status of both local background daemons.
func RuntimeSummary(studioHome string) DaemonRuntimeSummary {
	spid, surl := readStudioRuntime(studioHome)
	bpid := readAlivePID(filepath.Join(studioHome, "bridge.pid"))
	return DaemonRuntimeSummary{
		StudioRunning: spid > 0,
		StudioPID:     spid,
		StudioURL:     surl,
		BridgeRunning: bpid > 0,
		BridgePID:     bpid,
	}
}

// Stop stops both background daemons (Bridge + Studio API) cleanly by recorded PIDs without removing user data.
func Stop(ctx context.Context, studioHome string) error {
	switch runtime.GOOS {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.CommandContext(ctx, "launchctl", "bootout", domain+"/"+MacBridgeLabel).Run()
		_ = exec.CommandContext(ctx, "launchctl", "bootout", domain+"/"+MacStudioLabel).Run()
	case "linux":
		_ = exec.CommandContext(ctx, "systemctl", "--user", "stop", LinuxBridgeUnit).Run()
		_ = exec.CommandContext(ctx, "systemctl", "--user", "stop", LinuxStudioUnit).Run()
	case "windows":
		_ = exec.CommandContext(ctx, "schtasks", "/End", "/TN", WinBridgeTask).Run()
		_ = exec.CommandContext(ctx, "schtasks", "/End", "/TN", WinStudioTask).Run()
	}
	if bpid := readAlivePID(filepath.Join(studioHome, "bridge.pid")); bpid > 0 && bpid != os.Getpid() {
		_ = terminatePID(bpid)
	}
	if spid := readStudioRuntimePID(studioHome); spid > 0 && spid != os.Getpid() {
		_ = terminatePID(spid)
	}
	_ = os.Remove(filepath.Join(studioHome, "bridge.pid"))
	_ = os.Remove(filepath.Join(studioHome, "studio-runtime.json"))
	return nil
}

// DrainMarkerPath returns the cross-platform graceful drain control file path (used on Windows and as fallback).
func DrainMarkerPath(studioHome string) string {
	return filepath.Join(studioHome, "bridge.drain")
}

// TriggerDrain signals the running bridge daemon via SIGHUP (Unix) or drain marker file (Windows)
// to drain in-flight tasks before restarting.
func TriggerDrain(studioHome string) (string, error) {
	pidPath := filepath.Join(studioHome, "bridge.pid")
	b, err := os.ReadFile(pidPath)
	if err != nil {
		return "当前没有运行中的外部桥接守护进程（无需排空）", nil
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return "bridge.pid 内容无效", nil
	}
	if runtime.GOOS == "windows" {
		if !isPIDAlive(pid) {
			return fmt.Sprintf("进程 PID %d 未响应（可能已停止）", pid), nil
		}
		if err := os.WriteFile(DrainMarkerPath(studioHome), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
			return "", err
		}
		return fmt.Sprintf("已向 Windows 桥接进程 PID %d 写入平滑排空信号（--drain）", pid), nil
	}
	if err := signalDrainPID(pid); err != nil {
		return fmt.Sprintf("进程 PID %d 未响应（可能已停止）", pid), nil
	}
	return fmt.Sprintf("已向桥接进程 PID %d 发送平滑排空信号（--drain），将在在途任务完成后优雅重载", pid), nil
}

// ProbeAll checks the 5-service logical topology for the dashboard.
func ProbeAll(ctx context.Context, cfg *config.Config, personaOnline bool) []ServiceStatus {
	mgr := "systemd"
	switch runtime.GOOS {
	case "darwin":
		mgr = "launchd"
	case "windows":
		mgr = "schtasks"
	}
	bridgePID := readAlivePID(filepath.Join(cfg.StudioHome, "bridge.pid"))
	bridgeInstalled := isBridgeUnitInstalled()

	return []ServiceStatus{
		{
			ID: "persona-hub", Name: "persona-hub", Role: "主脑与知识库中枢",
			Installed: personaOnline, Running: personaOnline, Manager: mgr,
			Description: "Persona SuperAgent 权威中枢与多角色工作树编排",
		},
		{
			ID: "collector", Name: "collector (Command Bot)", Role: "事件入站与白名单验签",
			Installed: bridgeInstalled || cfg.CommandBot.Enabled, Running: bridgePID > 0, PID: bridgePID, Manager: mgr,
			Description: "官方长连接免公网监听指挥 Bot 指令与 Card 2.0 回调",
		},
		{
			ID: "runner", Name: "runner (Worker Pool)", Role: "并发队列与会话串行锁",
			Installed: bridgeInstalled || true, Running: bridgePID > 0, PID: bridgePID, Manager: mgr,
			Description: "并发派活、断线续办与 --drain 平滑排空不强杀",
		},
		{
			ID: "observer", Name: "observer (Digest Bot)", Role: "只读分拣与早晚报推送",
			Installed: cfg.DigestBot.Enabled, Running: bridgePID > 0 && cfg.DigestBot.Enabled, PID: bridgePID, Manager: mgr,
			Description: "只读身份隔离推送早间实证拍板卡、日报周报与 P0 告警",
		},
		{
			ID: "supervisor", Name: "supervisor (Studio Guard)", Role: "自愈巡检、CLI 更新与备份",
			Installed: true, Running: true, PID: os.Getpid(), Manager: "builtin",
			Description: "心跳监控、6-CLI 忙时跳过更新与 PostgreSQL 逻辑快照",
		},
	}
}

func isBridgeUnitInstalled() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	if runtime.GOOS == "darwin" {
		_, err = os.Stat(filepath.Join(home, "Library", "LaunchAgents", MacBridgeLabel+".plist"))
		return err == nil
	}
	if runtime.GOOS == "windows" {
		return exec.Command("schtasks", "/Query", "/TN", WinBridgeTask).Run() == nil
	}
	_, err = os.Stat(filepath.Join(home, ".config", "systemd", "user", LinuxBridgeUnit))
	return err == nil
}

func readAlivePID(pidPath string) int {
	b, err := os.ReadFile(pidPath)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	if !isPIDAlive(pid) {
		return 0
	}
	return pid
}

// WritePID records the running bridge PID atomically.
func WritePID(studioHome string) (func(), error) {
	if err := os.MkdirAll(studioHome, 0o700); err != nil {
		return func() {}, err
	}
	pidPath := filepath.Join(studioHome, "bridge.pid")
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		return func() {}, err
	}
	cleanup := func() {
		// Only remove if it still contains our own PID
		if b, err := os.ReadFile(pidPath); err == nil && strings.TrimSpace(string(b)) == strconv.Itoa(os.Getpid()) {
			_ = os.Remove(pidPath)
		}
	}
	return cleanup, nil
}

// WaitGraceful waits briefly for signal propagation in tests/reloads.
func WaitGraceful(d time.Duration) { time.Sleep(d) }
