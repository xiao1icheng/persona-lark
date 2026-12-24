package persona

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

func TestReadQuotaWindowsSanitizesAccountEmail(t *testing.T) {
	tmp := t.TempDir()
	usageDir := filepath.Join(tmp, "usage")
	if err := os.MkdirAll(usageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{
		"runtime:agy:abc": {
			"provider": "agy",
			"plan": "Pro",
			"account_label": "private-person@example.org",
			"windows": [{"label": "5h", "window_minutes": 300, "used_percent": 12.6, "resets_at": "2026-12-20T18:00:00Z"}],
			"sampled_at": "2026-12-20T15:00:00Z"
		}
	}`
	if err := os.WriteFile(filepath.Join(usageDir, "windows.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	wins, err := ReadQuotaWindows(tmp)
	if err != nil || len(wins) != 1 {
		t.Fatalf("ReadQuotaWindows failed: wins=%+v err=%v", wins, err)
	}
	if wins[0].RemainingPct != 87 || wins[0].Provider != "agy" || wins[0].Label != "5h" {
		t.Fatalf("unexpected window calculation: %+v", wins[0])
	}
	b, _ := json.Marshal(wins)
	if strings.Contains(string(b), "private-person@example.org") {
		t.Fatal("account_label email must never appear in QuotaWindow output")
	}
	if wins[0].AccountKey == "" {
		t.Fatalf("expected AccountKey populated for multi-account quota grouping, got %+v", wins[0])
	}
}

func TestSyncRoleModelsToPersonaSkipsCandidateRolesAndUsesPerRolePut(t *testing.T) {
	var bulkPutCalled bool
	perRolePuts := map[string]map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/model-roles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"revision":     12,
				"default_role": "dev1",
				"roles": map[string]any{
					"dev1": map[string]any{
						"launcher": "agy@backup2",
						"model":    "gemini-4-neon-xhigh",
						"candidates": []any{
							map[string]any{"launcher": "agy@backup2", "model": "gemini-4-neon-xhigh"},
						},
					},
					"fast": map[string]any{
						"launcher": "codex",
						"model":    "old-model",
					},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/model-roles":
			bulkPutCalled = true
			w.WriteHeader(http.StatusMethodNotAllowed)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/model-roles/"):
			roleID := strings.TrimPrefix(r.URL.Path, "/api/v1/model-roles/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			perRolePuts[roleID] = body
			_ = json.NewEncoder(w).Encode(map[string]any{"revision": 13})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	changed, ok, err := c.SyncRoleModelsToPersona(context.Background(), []config.RoleModel{
		{Role: "worker", Provider: "agy", Model: "gemini-flash-high"},
		{Role: "observer", Provider: "agy", Model: "gemini-flash"},
	})
	if err != nil || !ok {
		t.Fatalf("SyncRoleModelsToPersona failed: changed=%d ok=%v err=%v", changed, ok, err)
	}
	if bulkPutCalled {
		t.Fatal("must NEVER call deprecated 405 bulk PUT /api/v1/model-roles")
	}
	if _, touched := perRolePuts["dev1"]; touched {
		t.Fatalf("candidate-managed role dev1 must NOT be overwritten by coarse Studio preset: %+v", perRolePuts["dev1"])
	}
	if changed != 1 || perRolePuts["fast"]["launcher"] != "agy" || perRolePuts["fast"]["model"] != "gemini-flash" {
		t.Fatalf("expected non-candidate role fast updated via per-role PUT, got changed=%d puts=%+v", changed, perRolePuts)
	}
}
