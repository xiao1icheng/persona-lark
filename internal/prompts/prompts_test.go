// Author: xiaolicheng
package prompts

import (
	"strings"
	"testing"
)

func TestRoleDirectivesCoverAllFivePromptCategories(t *testing.T) {
	cases := []struct {
		role     string
		required []string
	}{
		{"fast", []string{"严格只读", "2~5 句"}},
		{"pm", []string{"严禁修改业务源码", "实证先行", "Non-Goals", "Given / When / Then"}},
		{"design", []string{"严禁修改业务源码", "Tooltip", "空态", "≥90%"}},
		{"dev1", []string{"S 级小改", "M/L 级", "禁碰测试分支", "强制交付契约"}},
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
