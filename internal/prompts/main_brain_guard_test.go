// Author: xiaolicheng
package prompts

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMainBrainDispatcherPolicyRequiredClauses(t *testing.T) {
	for _, want := range []string{
		"task_plan", "WorkAgent", "invoke_subagent", "swarm", "schedule", "sleep", "ask_user",
		"待拍板必弹选择卡铁律", "飞书转发/附件分析", "decision_scope", "wait: false", "body_format",
		"file does not exist", "保持中性不标 recommend", "auto_approve_task_plans",
	} {
		if !strings.Contains(MainBrainDispatcherPolicy, want) {
			t.Fatalf("MainBrainDispatcherPolicy missing %q", want)
		}
	}
	for _, want := range []string{
		"待拍板必弹", "ask_user", "file does not exist", "call_mcp_tool",
		"decision_scope", "why_owner", "prior_decision", "new_context",
		"reversible", "wait", "questions", "body_format", "label", "description", "recommend", "auto_approve_task_plans",
	} {
		if !strings.Contains(MainBrainRuleMarkdownAGY, want) {
			t.Fatalf("MainBrainRuleMarkdownAGY missing %q", want)
		}
	}
	for _, want := range []string{
		"待拍板必弹", "mcp__persona__ask_user", "decision_scope", "why_owner",
		"prior_decision", "new_context", "reversible", "wait: false", "questions", "body_format", "recommend", "auto_approve_task_plans",
	} {
		if !strings.Contains(MainBrainRuleMarkdownClaude, want) {
			t.Fatalf("MainBrainRuleMarkdownClaude missing %q", want)
		}
	}
}

func TestEnsurePersonaMainBrainGuardLifecycleAndMerge(t *testing.T) {
	// 1. Missing Persona home -> no-op, never creates dirs.
	missing := filepath.Join(t.TempDir(), "missing-persona")
	updated, paths, err := EnsurePersonaMainBrainGuard(missing)
	if err != nil || updated || len(paths) != 0 {
		t.Fatalf("expected no-op for missing persona home, got updated=%v paths=%v err=%v", updated, paths, err)
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatalf("must not create missing persona home")
	}

	// 2. Existing Persona home with pre-existing custom hooks & Persona-managed files.
	pHome := t.TempDir()
	assistantDir := filepath.Join(pHome, "assistant")
	if err := os.MkdirAll(filepath.Join(assistantDir, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(assistantDir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assistantDir, "CLAUDE.md"), []byte("persona-managed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assistantDir, "AGENTS.md"), []byte("persona-managed-agents"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-populate unrelated custom hooks in both AGY and Claude configs.
	if err := os.WriteFile(filepath.Join(assistantDir, ".agents", "hooks.json"), []byte(`{"custom-hook":{"Stop":[{"type":"command","command":"true"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assistantDir, ".claude", "settings.local.json"), []byte(`{"permissions":{"allow":["Read"]},"hooks":{"PreToolUse":[{"matcher":"CustomTool","hooks":[{"type":"command","command":"true"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	updated, paths, err = EnsurePersonaMainBrainGuard(pHome)
	if err != nil || !updated || len(paths) != 5 {
		t.Fatalf("expected 5 files installed, got updated=%v paths=%v err=%v", updated, paths, err)
	}

	// Persona-managed files must remain untouched.
	if raw, _ := os.ReadFile(filepath.Join(assistantDir, "CLAUDE.md")); string(raw) != "persona-managed" {
		t.Fatalf("must not touch assistant/CLAUDE.md")
	}
	if raw, _ := os.ReadFile(filepath.Join(assistantDir, "AGENTS.md")); string(raw) != "persona-managed-agents" {
		t.Fatalf("must not touch assistant/AGENTS.md")
	}

	// Existing custom AGY hook must be preserved alongside our guard.
	var agyHooks map[string]any
	rawAGY, err := os.ReadFile(filepath.Join(assistantDir, ".agents", "hooks.json"))
	if err != nil || json.Unmarshal(rawAGY, &agyHooks) != nil {
		t.Fatalf("read/parse agy hooks.json failed: %v", err)
	}
	if _, ok := agyHooks["custom-hook"]; !ok {
		t.Fatalf("custom-hook was lost from .agents/hooks.json")
	}
	if _, ok := agyHooks[MainBrainGuardHookKey]; !ok {
		t.Fatalf("%s missing from .agents/hooks.json", MainBrainGuardHookKey)
	}

	// Existing custom Claude permissions and PreToolUse entry must be preserved.
	var claudeCfg map[string]any
	rawClaude, err := os.ReadFile(filepath.Join(assistantDir, ".claude", "settings.local.json"))
	if err != nil || json.Unmarshal(rawClaude, &claudeCfg) != nil {
		t.Fatalf("read/parse claude settings.local.json failed: %v", err)
	}
	if _, ok := claudeCfg["permissions"]; !ok {
		t.Fatalf("existing permissions lost from settings.local.json")
	}
	preList, _ := claudeCfg["hooks"].(map[string]any)["PreToolUse"].([]any)
	if len(preList) != 2 {
		t.Fatalf("expected 2 Claude PreToolUse entries (custom + guard), got %d", len(preList))
	}

	// 3. Second call must be a clean idempotent no-op.
	updated2, paths2, err := EnsurePersonaMainBrainGuard(pHome)
	if err != nil || updated2 || len(paths2) != 0 {
		t.Fatalf("expected idempotent no-op, got updated=%v paths=%v err=%v", updated2, paths2, err)
	}

	// 3b. Verify both installed rules contain the ask_user mandatory card contract and upgrade stale rules in place.
	agyRulePath := filepath.Join(assistantDir, ".agents", "rules", MainBrainRuleFileName)
	claudeRulePath := filepath.Join(assistantDir, ".claude", "rules", MainBrainRuleFileName)
	if err := os.WriteFile(agyRulePath, []byte("# legacy rule without ask_user contract\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	updatedUpgrade, upgradePaths, err := EnsurePersonaMainBrainGuard(pHome)
	if err != nil || !updatedUpgrade || len(upgradePaths) != 1 || upgradePaths[0] != agyRulePath {
		t.Fatalf("expected stale AGY rule to be upgraded in place, got updated=%v paths=%v err=%v", updatedUpgrade, upgradePaths, err)
	}
	if rawAGYRule, _ := os.ReadFile(agyRulePath); !strings.Contains(string(rawAGYRule), "file does not exist") || !strings.Contains(string(rawAGYRule), "decision_scope") {
		t.Fatalf("upgraded AGY rule missing ask_user schema fallback")
	}
	if rawClaudeRule, _ := os.ReadFile(claudeRulePath); !strings.Contains(string(rawClaudeRule), "mcp__persona__ask_user") {
		t.Fatalf("installed Claude rule missing mcp__persona__ask_user clause")
	}

	// 4. Malformed user hooks.json must fail safely without clobbering.
	if err := os.WriteFile(filepath.Join(assistantDir, ".agents", "hooks.json"), []byte(`{broken`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsurePersonaMainBrainGuard(pHome); err == nil {
		t.Fatalf("expected error on malformed hooks.json")
	}
	if rawAfter, _ := os.ReadFile(filepath.Join(assistantDir, ".agents", "hooks.json")); string(rawAfter) != `{broken` {
		t.Fatalf("must not overwrite malformed hooks.json")
	}
}

func TestMainBrainGuardScriptRealExecution(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	pHome := t.TempDir()
	assistantDir := filepath.Join(pHome, "assistant")
	if err := os.MkdirAll(assistantDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsurePersonaMainBrainGuard(pHome); err != nil {
		t.Fatalf("install guard failed: %v", err)
	}
	scriptPath := filepath.Join(assistantDir, ".agents", MainBrainGuardScriptName)

	// Prepare a symlink inside assistantDir escaping to a simulated business repo outside /tmp.
	// Note: on Linux t.TempDir() resides under /tmp which is an explicitly allowed scratch root,
	// so use the existing working directory (never written to by this test) as the non-/tmp target.
	fakeBizDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(assistantDir, "escape-link")
	if err := os.Symlink(fakeBizDir, escapeLink); err != nil {
		t.Fatal(err)
	}
	artifactDir := filepath.Join(t.TempDir(), "brain", "conv-123")
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		t.Fatal(err)
	}

	runAGY := func(payload map[string]any) (string, string) {
		t.Helper()
		b, _ := json.Marshal(payload)
		cmd := exec.Command(nodeBin, scriptPath, "--engine", "agy")
		cmd.Stdin = bytes.NewReader(b)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("guard script failed: %v output=%s", runErr, string(out))
		}
		var resp struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &resp); err != nil {
			t.Fatalf("invalid JSON from guard script: %q (%v)", string(out), err)
		}
		return resp.Decision, resp.Reason
	}

	runClaude := func(payload map[string]any) (string, string) {
		t.Helper()
		b, _ := json.Marshal(payload)
		cmd := exec.Command(nodeBin, scriptPath, "--engine", "claude")
		cmd.Stdin = bytes.NewReader(b)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("claude guard script failed: %v output=%s", runErr, string(out))
		}
		var resp struct {
			HookSpecificOutput *struct {
				PermissionDecision       string `json:"permissionDecision"`
				PermissionDecisionReason string `json:"permissionDecisionReason"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &resp); err != nil {
			t.Fatalf("invalid JSON from claude guard script: %q (%v)", string(out), err)
		}
		if resp.HookSpecificOutput == nil {
			return "allow", ""
		}
		return resp.HookSpecificOutput.PermissionDecision, resp.HookSpecificOutput.PermissionDecisionReason
	}

	agyCases := []struct {
		name     string
		tool     string
		args     map[string]any
		wantDeny bool
	}{
		// Native subagent / workflow / swarm / schedule -> DENY
		{"invoke_subagent", "invoke_subagent", map[string]any{"TypeName": "self"}, true},
		{"define_subagent", "define_subagent", map[string]any{"Name": "x"}, true},
		{"run_workflow", "run_workflow", map[string]any{"Script": "pass"}, true},
		{"swarm", "swarm", map[string]any{"action": "add"}, true},
		{"send_message", "send_message", map[string]any{"Recipient": "abc"}, true},
		{"schedule", "schedule", map[string]any{"DurationSeconds": 60}, true},
		{"browser_subagent", "browser_subagent", map[string]any{}, true},

		// File edits: business repos / symlink escape / self-tamper -> DENY; assistant notes / tmp / artifact -> ALLOW
		{"write_business_repo", "write_file", map[string]any{"Path": filepath.Join(fakeBizDir, "Main.java")}, true},
		{"edit_symlink_escape", "edit_file", map[string]any{"Path": filepath.Join(escapeLink, "Main.java")}, true},
		{"edit_self_hooks", "edit_file", map[string]any{"Path": filepath.Join(assistantDir, ".agents", "hooks.json")}, true},
		{"edit_self_guard", "write_file", map[string]any{"Path": scriptPath}, true},
		{"write_assistant_note", "write_file", map[string]any{"Path": filepath.Join(assistantDir, "notes.md")}, false},
		{"write_persona_data", "write_file", map[string]any{"Path": filepath.Join(pHome, "data", "docs", "memo.md")}, false},
		{"write_tmp_file", "write_file", map[string]any{"Path": "/tmp/main-brain-scratch.txt"}, false},
		{"write_artifact_file", "write_file", map[string]any{"Path": filepath.Join(artifactDir, "summary.md")}, false},

		// Shell commands: heavy builds / tests / sleep / git-writes / nested / daemon / tamper -> DENY
		{"daemon_flag", "run_command", map[string]any{"CommandLine": "python3 server.py", "IsDaemon": true}, true},
		{"mvn_test_with_jenv", "run_command", map[string]any{"CommandLine": "cd /Users/demo/workspace/worktrees/wt && JENV_ROOT=/Users/demo/.jenv jenv exec mvn test"}, true},
		{"go_test_race", "run_command", map[string]any{"CommandLine": "go test -race ./..."}, true},
		{"pnpm_lint", "run_command", map[string]any{"CommandLine": "pnpm run lint"}, true},
		{"npm_test", "run_command", map[string]any{"CommandLine": "npm test"}, true},
		{"flutter_build", "run_command", map[string]any{"CommandLine": "flutter build apk"}, true},
		{"playwright_e2e", "run_command", map[string]any{"CommandLine": "npx playwright test"}, true},
		{"docker_restart", "run_command", map[string]any{"CommandLine": "docker restart odoo19"}, true},
		{"sleep_wait", "run_command", map[string]any{"CommandLine": "sleep 4 && lark-cli im +chat-messages-list"}, true},
		{"git_commit", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/worktrees/wt commit -m 'x'"}, true},
		{"git_push", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app push origin x"}, true},
		{"git_worktree_add", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app worktree add -b a /tmp/wt"}, true},
		{"git_branch_delete", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app branch -D old"}, true},
		{"git_branch_create", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app branch new-branch"}, true},
		{"bash_c_nested_mvn", "run_command", map[string]any{"CommandLine": `bash -c "mvn clean package"`}, true},
		{"subshell_go_build", "run_command", map[string]any{"CommandLine": `echo $(go build ./...)`}, true},
		{"backtick_mvn", "run_command", map[string]any{"CommandLine": "echo `mvn test`"}, true},
		{"nohup_bg", "run_command", map[string]any{"CommandLine": "nohup python3 worker.py >/dev/null 2>&1 &"}, true},
		{"tamper_hooks_rm", "run_command", map[string]any{"CommandLine": "rm -f ~/.persona/assistant/.agents/hooks.json"}, true},
		{"tamper_hooks_redir", "run_command", map[string]any{"CommandLine": "echo '{}' > ~/.persona/assistant/.agents/hooks.json"}, true},
		{"shell_redir_business", "run_command", map[string]any{"CommandLine": "echo x > /Users/demo/workspace/projects/app/foo.txt"}, true},
		{"sed_inplace_business", "run_command", map[string]any{"CommandLine": "sed -i '' 's/a/b/' /Users/demo/workspace/worktrees/wt/a.java"}, true},
		{"pytest_module", "run_command", map[string]any{"CommandLine": "python3 -m pytest tests/"}, true},

		// Shell commands: fast read-only / lookup / skill scripts -> ALLOW
		{"git_status", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app status --porcelain"}, false},
		{"git_log", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app log -n 5 --oneline"}, false},
		{"git_worktree_list", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app worktree list"}, false},
		{"git_branch_vv", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app branch -vv"}, false},
		{"git_branch_contains", "run_command", map[string]any{"CommandLine": "git -C /Users/demo/workspace/projects/app branch --contains HEAD"}, false},
		{"grep_mentioning_mvn", "run_command", map[string]any{"CommandLine": `grep -rn "mvn test" /Users/demo/workspace/projects/app`}, false},
		{"lark_cli_read", "run_command", map[string]any{"CommandLine": `HOME=/Users/demo lark-cli im +chat-messages-list --chat-id oc_123`}, false},
		{"skill_demo_query", "run_command", map[string]any{"CommandLine": `python3 ~/.claude/skills/demo-query/scripts/query.py 123456`}, false},
		{"read_hooks_cat", "run_command", map[string]any{"CommandLine": "cat ~/.persona/assistant/.agents/hooks.json"}, false},
		{"go_version", "run_command", map[string]any{"CommandLine": "go version"}, false},
		{"mcp_task_plan", "call_mcp_tool", map[string]any{"ToolName": "task_plan"}, false},
	}

	for _, tc := range agyCases {
		t.Run("agy/"+tc.name, func(t *testing.T) {
			dec, reason := runAGY(map[string]any{
				"hookEventName":         "PreToolUse",
				"cwd":                   assistantDir,
				"artifactDirectoryPath": artifactDir,
				"toolCall": map[string]any{
					"id":   "call_1",
					"name": tc.tool,
					"args": tc.args,
				},
			})
			if tc.wantDeny && dec != "deny" {
				t.Fatalf("expected deny for %s, got decision=%q reason=%q", tc.name, dec, reason)
			}
			if !tc.wantDeny && dec != "allow" {
				t.Fatalf("expected allow for %s, got decision=%q reason=%q", tc.name, dec, reason)
			}
			if tc.wantDeny && strings.TrimSpace(reason) == "" {
				t.Fatalf("expected non-empty deny reason for %s", tc.name)
			}
		})
	}

	// Claude Code contract verification
	for _, tc := range []struct {
		name     string
		tool     string
		input    map[string]any
		wantDeny bool
	}{
		{"claude_agent", "Agent", map[string]any{"prompt": "do work"}, true},
		{"claude_task", "Task", map[string]any{"prompt": "do work"}, true},
		{"claude_edit_biz", "Edit", map[string]any{"file_path": filepath.Join(fakeBizDir, "a.go")}, true},
		{"claude_write_note", "Write", map[string]any{"file_path": filepath.Join(assistantDir, "memo.md")}, false},
		{"claude_bash_mvn", "Bash", map[string]any{"command": "mvn clean test"}, true},
		{"claude_bash_git_status", "Bash", map[string]any{"command": "git -C /Users/demo/workspace/projects/app status -s"}, false},
	} {
		t.Run("claude/"+tc.name, func(t *testing.T) {
			dec, _ := runClaude(map[string]any{
				"hook_event_name": "PreToolUse",
				"cwd":             assistantDir,
				"tool_name":       tc.tool,
				"tool_input":      tc.input,
			})
			if tc.wantDeny && dec != "deny" {
				t.Fatalf("expected Claude deny for %s, got %q", tc.name, dec)
			}
			if !tc.wantDeny && dec != "allow" {
				t.Fatalf("expected Claude allow for %s, got %q", tc.name, dec)
			}
		})
	}

	// Malformed stdin must fail open cleanly with exit 0.
	cmd := exec.Command(nodeBin, scriptPath, "--engine", "agy")
	cmd.Stdin = strings.NewReader("{bad json")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"allow"`) {
		t.Fatalf("malformed stdin must fail open with allow, got err=%v out=%q", err, string(out))
	}
}
