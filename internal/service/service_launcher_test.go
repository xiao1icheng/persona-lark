// Author: xiaolicheng
package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderWindowsHiddenLauncher(t *testing.T) {
	cmd := RenderWindowsLauncherCmd(`C:\Program Files\PersonaLarkStudio\persona-lark-studio.exe`, `C:\Users\demo\.persona-lark-studio`)
	if !strings.Contains(cmd, "PERSONA_LARK_STUDIO_HOME=") || !strings.Contains(cmd, "bridge --home") || !strings.Contains(cmd, "if not exist") {
		t.Fatalf("unexpected cmd launcher: %s", cmd)
	}
	vbs := RenderWindowsHiddenVBS(`C:\Users\demo\.persona-lark-studio\start-bridge.cmd`)
	if !strings.Contains(vbs, `CreateObject("WScript.Shell")`) || !strings.Contains(vbs, `, 0, False`) {
		t.Fatalf("expected hidden WSH Run(..., 0, False), got: %s", vbs)
	}
}

func TestRenderStudioDaemonUnits(t *testing.T) {
	mac := RenderMacStudioPlist("/usr/local/bin/persona-lark-studio", "/tmp/demo-home", "cli_demo_profile")
	if !strings.Contains(mac, MacStudioLabel) || !strings.Contains(mac, "<string>studio</string>") || !strings.Contains(mac, "STUDIO_INBOX_PROFILE") {
		t.Fatalf("unexpected macOS studio plist: %s", mac)
	}
	if strings.Contains(mac, "<key>ProcessType</key>") || strings.Contains(mac, "<string>Background</string>") || strings.Contains(mac, "<key>Nice</key>") {
		t.Fatalf("macOS studio plist must not throttle daemon with Background/Nice=10: %s", mac)
	}
	bridgeMac := RenderMacPlist("/usr/local/bin/persona-lark-studio", "/tmp/demo-home")
	if !strings.Contains(bridgeMac, MacBridgeLabel) || !strings.Contains(bridgeMac, "<string>bridge</string>") {
		t.Fatalf("unexpected macOS bridge plist: %s", bridgeMac)
	}
	if strings.Contains(bridgeMac, "<key>ProcessType</key>") || strings.Contains(bridgeMac, "<string>Background</string>") || strings.Contains(bridgeMac, "<key>Nice</key>") {
		t.Fatalf("macOS bridge plist must not throttle daemon with Background/Nice=10: %s", bridgeMac)
	}
	lin := RenderSystemdStudioUnit("/usr/local/bin/persona-lark-studio", "/tmp/demo-home", "")
	if !strings.Contains(lin, "studio --home /tmp/demo-home --port 18770") || strings.Contains(lin, "STUDIO_INBOX_PROFILE") {
		t.Fatalf("unexpected systemd studio unit: %s", lin)
	}
	win := RenderWindowsStudioLauncherCmd(`C:\App\persona-lark-studio.exe`, `C:\Users\demo\.persona-lark-studio`)
	if !strings.Contains(win, "studio --home") || !strings.Contains(win, "--port 18770") || !strings.Contains(win, "if not exist") {
		t.Fatalf("unexpected windows studio launcher: %s", win)
	}
}

func TestRuntimeSummaryAliveAndStalePIDs(t *testing.T) {
	tmp := t.TempDir()
	// Empty dir -> both false
	s0 := RuntimeSummary(tmp)
	if s0.StudioRunning || s0.BridgeRunning {
		t.Fatalf("expected stopped on empty home, got %+v", s0)
	}
	// Stale / impossible PID -> both false
	_ = os.WriteFile(filepath.Join(tmp, "bridge.pid"), []byte("99999999\n"), 0o600)
	_ = os.WriteFile(filepath.Join(tmp, "studio-runtime.json"), []byte(`{"url":"http://127.0.0.1:18770","token":"t","pid":99999999}`), 0o600)
	s1 := RuntimeSummary(tmp)
	if s1.StudioRunning || s1.BridgeRunning {
		t.Fatalf("expected stale pids ignored, got %+v", s1)
	}
	// Current live process PID -> both detected running
	myPID := os.Getpid()
	_ = os.WriteFile(filepath.Join(tmp, "bridge.pid"), []byte(fmt.Sprintf("%d\n", myPID)), 0o600)
	_ = os.WriteFile(filepath.Join(tmp, "studio-runtime.json"), []byte(fmt.Sprintf(`{"url":"http://127.0.0.1:18770","token":"t","pid":%d}`, myPID)), 0o600)
	s2 := RuntimeSummary(tmp)
	if !s2.StudioRunning || s2.StudioPID != myPID || s2.StudioURL != "http://127.0.0.1:18770" || !s2.BridgeRunning || s2.BridgePID != myPID {
		t.Fatalf("expected both alive for pid %d, got %+v", myPID, s2)
	}
}
