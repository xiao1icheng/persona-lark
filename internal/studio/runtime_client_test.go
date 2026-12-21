package studio

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalRuntimeClientInboxAndTodosIPC(t *testing.T) {
	tmp := t.TempDir()
	paused := false
	completedID := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != "tok_local_test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/inbox":
			if r.Method == http.MethodPost {
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				paused = body["choice"] == "pause"
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"paused": paused,
				"drafts": []map[string]string{
					{"status": "pending"},
					{"status": "snoozed"},
					{"status": "sent"},
				},
				"learning": map[string]any{
					"debounce_sec":      12,
					"coalesced_saved":   4,
					"examples_count":    9,
					"adoption_rate_pct": 85.5,
				},
			})
		case "/api/todos":
			if r.Method == http.MethodPost {
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				completedID = body["id"] + ":" + body["source"]
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]string{
					{"id": "td_1", "summary": "确认版本", "source": "local", "due": "2026-12-22"},
				},
				"note": "ok",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := WriteRuntimeInfo(tmp, srv.URL, "tok_local_test"); err != nil {
		t.Fatalf("WriteRuntimeInfo failed: %v", err)
	}
	info, err := os.Stat(filepath.Join(tmp, runtimeInfoFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 runtime info file, got err=%v mode=%v", err, info.Mode().Perm())
	}

	cli := NewLocalRuntimeClient(tmp)
	v, ok := cli.InboxStatus(t.Context())
	if !ok || v.Paused || v.Pending != 1 || v.Snoozed != 1 || v.DebounceSec != 12 || v.Samples != 9 {
		t.Fatalf("unexpected InboxStatus: ok=%v view=%+v", ok, v)
	}
	if err := cli.SetInboxPause(t.Context(), true); err != nil {
		t.Fatalf("SetInboxPause failed: %v", err)
	}
	v2, ok := cli.InboxStatus(t.Context())
	if !ok || !v2.Paused {
		t.Fatalf("expected paused=true after SetInboxPause, got ok=%v view=%+v", ok, v2)
	}

	todos, note, ok := cli.ListTodos(t.Context())
	if !ok || len(todos) != 1 || todos[0].ID != "td_1" || note != "ok" {
		t.Fatalf("unexpected ListTodos: ok=%v todos=%+v note=%q", ok, todos, note)
	}
	handled, err := cli.CompleteTodo(t.Context(), "td_1", "local")
	if err != nil || !handled || completedID != "td_1:local" {
		t.Fatalf("CompleteTodo failed: handled=%v err=%v completedID=%q", handled, err, completedID)
	}

	RemoveRuntimeInfo(tmp)
	if _, err := os.Stat(filepath.Join(tmp, runtimeInfoFile)); !os.IsNotExist(err) {
		t.Fatalf("expected RemoveRuntimeInfo to delete file, got err=%v", err)
	}
}
