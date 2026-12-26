// Author: xiaolicheng
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadData_PrefersStudioAPIWithoutDiskFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != "tok_api_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/config":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"config": map[string]any{
					"owner_open_id": "ou_api_owner",
					"models":        map[string]any{"mode": "codex"},
					"command_bot":   map[string]any{"enabled": true, "app_id": "cli_test"},
				},
			})
		case "/api/overview":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":             true,
				"outbox_pending": 3,
				"tasks": []map[string]any{
					{"task_id": "tsk_api_1", "title": "API Task", "status": "running"},
				},
				"triage_items": []map[string]any{
					{"id": "tri_1", "category": "decision", "title": "Decision", "executed": false},
				},
			})
		case "/api/inbox":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":                true,
				"paused":            false,
				"group_at_me":       true,
				"vip_watch_enabled": true,
				"vip_watch_senders": map[string]string{"ou_boss": "Boss"},
				"drafts": []map[string]any{
					{"status": "pending", "is_vip_radar": true},
					{"status": "pending", "is_vip_radar": false},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Empty disk directory: zero JSON files on disk, yet loadData() must succeed via Studio API!
	a := &app{
		studioHome:  t.TempDir(),
		studioURL:   srv.URL,
		studioToken: "tok_api_test",
	}
	cfg, st, met, configured := a.loadData()
	if !configured {
		t.Fatalf("expected configured=true from Studio API")
	}
	if cfg.OwnerOpenID != "ou_api_owner" || cfg.Models.Mode != "codex" {
		t.Fatalf("unexpected cfg from API: %+v", cfg)
	}
	if len(st.Tasks) != 1 || st.Tasks["tsk_api_1"].Status != "running" {
		t.Fatalf("unexpected tasks from API: %+v", st.Tasks)
	}
	if met.OutboxPending != 3 || met.PendingDrafts != 2 || met.VipPending != 1 || !met.VipWatchEnabled || met.VipWatchCount != 1 {
		t.Fatalf("unexpected metrics from API: %+v", met)
	}
}

func TestLoadData_FallsBackToDiskWhenStudioOffline(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"owner_open_id":"ou_disk_owner","models":{"mode":"agy"}}`), 0o600)
	a := &app{studioHome: dir}
	cfg, _, _, configured := a.loadData()
	if !configured || cfg.OwnerOpenID != "ou_disk_owner" || cfg.Models.Mode != "agy" {
		t.Fatalf("offline disk fallback failed: configured=%v cfg=%+v", configured, cfg)
	}
}
