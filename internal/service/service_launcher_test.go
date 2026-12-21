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
