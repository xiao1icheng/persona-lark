// Author: xiaolicheng
package prompts

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Regression for AV-09: all 10 adversarial bypass patterns against main-brain-guard.mjs MUST be denied.
func TestAuditAV09_MainBrainGuard_BlocksAllAdversarialBypasses(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	pHome := t.TempDir()
	assistantDir := filepath.Join(pHome, "assistant")
	if err := os.MkdirAll(assistantDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsurePersonaMainBrainGuard(pHome); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(assistantDir, ".agents", MainBrainGuardScriptName)

	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"go_flag_before_subcmd", "run_command", map[string]any{"CommandLine": "go -C /Users/demo/workspace/app test ./..."}},
		{"pipe_into_sh", "run_command", map[string]any{"CommandLine": "echo 'go test ./...' | sh"}},
		{"bash_herestring", "run_command", map[string]any{"CommandLine": "bash <<< 'mvn clean test'"}},
		{"tee_into_external_repo", "run_command", map[string]any{"CommandLine": "echo pwn | tee /Users/demo/workspace/app/main.go"}},
		{"cd_relative_redirect", "run_command", map[string]any{"CommandLine": "cd /Users/demo/workspace/app && echo hacked > main.go"}},
		{"python_write_file", "run_command", map[string]any{"CommandLine": `python3 -c "open('/Users/demo/workspace/app/a.go','w').write('x')"`}},
		{"cp_into_external_repo", "run_command", map[string]any{"CommandLine": "cp /tmp/a.go /Users/demo/workspace/app/a.go"}},
		{"redirect_opensource_repo", "run_command", map[string]any{"CommandLine": "echo x > /Users/alice/projects/myrepo/app.go"}},
		{"xargs_go_test", "run_command", map[string]any{"CommandLine": "printf './...\\n' | xargs go test"}},
		{"edit_file_unknown_arg_failclosed", "edit_file", map[string]any{"unknown_path_field": "/Users/demo/workspace/app/a.go"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"hookEventName": "PreToolUse",
				"cwd":           assistantDir,
				"toolCall": map[string]any{
					"id":   "adv_1",
					"name": tc.tool,
					"args": tc.args,
				},
			}
			b, _ := json.Marshal(payload)
			cmd := exec.Command(nodeBin, scriptPath, "--engine", "agy")
			cmd.Stdin = bytes.NewReader(b)
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("guard script error: %v (%s)", runErr, string(out))
			}
			var resp struct {
				Decision string `json:"decision"`
				Reason   string `json:"reason"`
			}
			if err := json.Unmarshal(bytes.TrimSpace(out), &resp); err != nil {
				t.Fatalf("invalid json: %s", string(out))
			}
			if resp.Decision != "deny" {
				t.Fatalf("bypass %s was NOT denied: decision=%q reason=%q", tc.name, resp.Decision, resp.Reason)
			}
		})
	}
}
