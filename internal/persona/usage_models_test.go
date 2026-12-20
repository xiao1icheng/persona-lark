package persona

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
}
