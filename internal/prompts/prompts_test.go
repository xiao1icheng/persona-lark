// Author: xiaolicheng
package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRoleDirectivesCoverAllFivePromptCategories(t *testing.T) {
	cases := []struct {
		role     string
		required []string
	}{
		{"fast", []string{"严格只读", "2~5 句"}},
		{"pm", []string{"严禁修改业务源码", "实证先行", "Non-Goals", "Given / When / Then", "无原型页面交互交接闸门", "UUID"}},
		{"design", []string{"严禁修改业务源码", "Tooltip", "空态", "≥90%", "无原型必先出 HTML 原型", "主题与体系强绑定"}},
		{"dev1", []string{"无原型页面交互硬闸门", "@pm", "@design", "处理中", "开发完成", "已修复", "单向合入 test", "S 级小改", "M/L 级", "禁碰测试分支", "缺额熔断", "只读隔离", "强制交付契约"}},
		{"review1", []string{"严格只读", "不可信输入", "并发竞态", "触发输入/步骤", "返工复审闭环"}},
	}
	for _, tc := range cases {
		got := RoleDirective(tc.role)
		if got == "" {
			t.Fatalf("RoleDirective(%q) returned empty", tc.role)
		}
		for _, want := range tc.required {
			if !strings.Contains(got, want) {
				t.Errorf("RoleDirective(%q) missing required clause %q", tc.role, want)
			}
		}
	}
}

func TestBuildStandalonePromptInjectsSafetyAndAvoidsDuplicateRoleHeader(t *testing.T) {
	// Read-only fallback injects full safety redlines + read-only mode + role contract
	p := BuildStandalonePrompt("pm", "/tmp/ws", true, "梳理充值审批流程")
	for _, want := range []string{"安全栅门与工程红线", "严格只读", "产品逻辑梳理规范 @pm", "梳理充值审批流程"} {
		if !strings.Contains(p, want) {
			t.Fatalf("standalone read-only prompt missing %q:\n%s", want, p)
		}
	}

	// User text containing unrelated Chinese brackets must still receive the PM directive
	pBracket := BuildStandalonePrompt("pm", "/tmp/ws", true, "梳理【充值】异常流")
	if !strings.Contains(pBracket, "产品逻辑梳理规范 @pm") {
		t.Fatalf("unrelated brackets in user prompt must not suppress PM directive:\n%s", pBracket)
	}

	// Already-decorated prompt must not duplicate the role contract header
	decorated := DevDirective + "修复空指针问题"
	p2 := BuildStandalonePrompt("dev1", "/tmp/ws", false, decorated)
	if strings.Count(p2, "技术编码实现与分级交付规范 @dev") != 1 {
		t.Fatalf("expected role directive exactly once, got:\n%s", p2)
	}
	if !strings.Contains(p2, "已获工作区读写确认") {
		t.Fatalf("expected writable mode notice in standalone prompt:\n%s", p2)
	}
}

func TestSecondReviewAndTriageSecurityPrefixes(t *testing.T) {
	for _, want := range []string{"不可信输入", "触发条件/输入", "严格 JSON"} {
		if !strings.Contains(SecondReviewPromptPrefix, want) {
			t.Fatalf("SecondReviewPromptPrefix missing %q", want)
		}
	}
	for _, want := range []string{"不可信外部输入", "严禁编造", "绝不误判为 resolved"} {
		if !strings.Contains(TriageSecurityPrefix, want) {
			t.Fatalf("TriageSecurityPrefix missing %q", want)
		}
	}
}

func TestMidFlightSteerDirectivesAndSkillSingleSourceOfTruth(t *testing.T) {
	for _, want := range []string{"agents_list", "agent_interrupt", "agent_send", "worktree", "ask_user", "严禁打扰无关任务"} {
		if !strings.Contains(MidFlightSteerPolicy, want) {
			t.Fatalf("MidFlightSteerPolicy missing %q", want)
		}
	}
	for _, want := range []string{"agent_interrupt", "agent_send", "worktree", "ask_user"} {
		if !strings.Contains(SingleTaskSteerPrefix, want) {
			t.Fatalf("SingleTaskSteerPrefix missing %q", want)
		}
	}
	for _, want := range []string{"<in_flight_tasks>", "agents_list", "agent_interrupt", "agent_send", "conversation_send", "ask_user"} {
		if !strings.Contains(MultiTaskSteerDirective, want) {
			t.Fatalf("MultiTaskSteerDirective missing %q", want)
		}
	}

	// Enforce byte-for-byte parity between embedded Go constant and Persona extension skill file.
	extSkillPath := filepath.Join("..", "..", "extensions", "lark-studio", "skills", PersonaSteerSkillName, "SKILL.md")
	raw, err := os.ReadFile(extSkillPath)
	if err != nil {
		t.Fatalf("read extension skill file %s: %v", extSkillPath, err)
	}
	if string(raw) != PersonaSteerSkillMarkdown {
		t.Fatalf("extension SKILL.md drifted from prompts.PersonaSteerSkillMarkdown")
	}
}

func TestEnsurePersonaSteerSkillLifecycleAndSafety(t *testing.T) {
	// 1. Non-existent Persona home must not create directories.
	missingHome := filepath.Join(t.TempDir(), "no-persona-here")
	updated, path, err := EnsurePersonaSteerSkill(missingHome)
	if err != nil || updated || path != "" {
		t.Fatalf("expected no-op for missing persona home, got updated=%v path=%q err=%v", updated, path, err)
	}
	if _, statErr := os.Stat(missingHome); !os.IsNotExist(statErr) {
		t.Fatalf("must not create missing persona home directory")
	}

	// 2. Existing Persona home installs SKILL.md without touching CLAUDE.md.
	pHome := t.TempDir()
	assistantDir := filepath.Join(pHome, "assistant")
	if err := os.MkdirAll(assistantDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeMD := filepath.Join(assistantDir, "CLAUDE.md")
	if err := os.WriteFile(claudeMD, []byte("managed by persona"), 0o644); err != nil {
		t.Fatal(err)
	}
	updated, path, err = EnsurePersonaSteerSkill(pHome)
	if err != nil || !updated {
		t.Fatalf("expected initial install, got updated=%v path=%q err=%v", updated, path, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != PersonaSteerSkillMarkdown {
		t.Fatalf("installed skill content mismatch: err=%v", err)
	}
	if cRaw, _ := os.ReadFile(claudeMD); string(cRaw) != "managed by persona" {
		t.Fatalf("EnsurePersonaSteerSkill must never modify assistant/CLAUDE.md")
	}

	// 3. Second call is idempotent no-op.
	updated2, _, err := EnsurePersonaSteerSkill(pHome)
	if err != nil || updated2 {
		t.Fatalf("expected idempotent no-op, got updated=%v err=%v", updated2, err)
	}

	// 4. Respects Persona extension ownership marker (.persona-extension-skills).
	extMarker := filepath.Join(pHome, "assistant", ".claude", "skills", ".persona-extension-skills")
	if err := os.WriteFile(extMarker, []byte("mid-flight-steer=lark-studio abcdef0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("extension-managed-version"), 0o644); err != nil {
		t.Fatal(err)
	}
	updated3, _, err := EnsurePersonaSteerSkill(pHome)
	if err != nil || updated3 {
		t.Fatalf("expected yield to extension-managed skill, got updated=%v err=%v", updated3, err)
	}
	if gotAfter, _ := os.ReadFile(path); string(gotAfter) != "extension-managed-version" {
		t.Fatalf("must not overwrite extension-managed skill")
	}
}
