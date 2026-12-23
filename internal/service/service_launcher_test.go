// Author: xiaolicheng
package service

import (
	"strings"
	"testing"
)

func TestRenderWindowsHiddenLauncher(t *testing.T) {
	cmd := RenderWindowsLauncherCmd(`C:\Program Files\PersonaLarkStudio\persona-lark-studio.exe`, `C:\Users\demo\.persona-lark-studio`)
	if !strings.Contains(cmd, "PERSONA_LARK_STUDIO_HOME=") || !strings.Contains(cmd, "bridge --home") {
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
	lin := RenderSystemdStudioUnit("/usr/local/bin/persona-lark-studio", "/tmp/demo-home", "")
	if !strings.Contains(lin, "studio --home /tmp/demo-home --port 18770") || strings.Contains(lin, "STUDIO_INBOX_PROFILE") {
		t.Fatalf("unexpected systemd studio unit: %s", lin)
	}
	win := RenderWindowsStudioLauncherCmd(`C:\App\persona-lark-studio.exe`, `C:\Users\demo\.persona-lark-studio`)
	if !strings.Contains(win, "studio --home") || !strings.Contains(win, "--port 18770") {
		t.Fatalf("unexpected windows studio launcher: %s", win)
	}
}
