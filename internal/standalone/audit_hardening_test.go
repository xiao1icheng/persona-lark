// Author: xiaolicheng
package standalone

import (
	"context"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/accountpool"
)

func TestAudit_CodebuddyRefusesReadOnly(t *testing.T) {
	_, err := defaultExecCLI(context.Background(), "codebuddy", accountpool.AccountState{}, nil, RunRequest{
		Prompt:   "read status",
		ReadOnly: true,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected codebuddy read-only fail-closed error, got %v", err)
	}
	for _, tool := range []string{"edit_file(*)", "run_command(*)", "mcp_*(*)"} {
		if !strings.Contains(agyReadOnlySettings, tool) {
			t.Fatalf("agyReadOnlySettings missing %s", tool)
		}
	}
}
