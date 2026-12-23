// Author: xiaolicheng
package studio

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func newQueueTestStudio(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default(dir)
	cfg.Workspaces = map[string]string{"demo": filepath.Join(dir, "demo")}
	cfg.DefaultCWD = cfg.Workspaces["demo"]
	if _, err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := secrets.New(filepath.Join(dir, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer("test", cfg, v, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return srv, srv.Handler()
}

func doQueueJSON(t *testing.T, h http.Handler, token, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:18770"+path, &buf)
	req.Host = "127.0.0.1:18770"
	req.Header.Set("X-Studio-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func TestStudioQueueEndpointsLifecycleAndValidation(t *testing.T) {
	srv, h := newQueueTestStudio(t)
	tok := srv.SessionToken()

	// 1. Hot-adjust concurrency & queue cap & pause via /api/queue/settings.
	code, resp := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{
		"max_concurrent": 5,
		"max_queue_size": 1,
		"paused":         true,
	})
	if code != 200 || resp["ok"] != true {
		t.Fatalf("settings update failed: code=%d resp=%+v", code, resp)
	}
	ctrl := resp["control"].(map[string]any)
	if int(ctrl["max_concurrent"].(float64)) != 5 || int(ctrl["max_queue_size"].(float64)) != 1 || ctrl["paused"] != true {
		t.Fatalf("unexpected control payload: %+v", ctrl)
	}
	// Verify persisted to config.json too.
	reloadedCfg, err := config.Load(srv.cfg.StudioHome)
	if err != nil || reloadedCfg.MaxConcurrent != 5 || reloadedCfg.EffectiveQueue().MaxQueueSize != 1 {
		t.Fatalf("config.json not updated: cfg=%+v err=%v", reloadedCfg, err)
	}

	// Invalid bounds must return 400.
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{"max_concurrent": 99}); c != 400 {
		t.Fatalf("expected 400 for max_concurrent=99, got %d", c)
	}
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{"max_queue_size": 500}); c != 400 {
		t.Fatalf("expected 400 for max_queue_size=500, got %d", c)
	}

	// 2. Create first task -> queued; second task -> overflows into backlog (cap=1).
	code, r1 := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks", map[string]any{
		"title": "队列任务A", "prompt": "check A", "cwd": "@demo", "role": "fast", "priority": "P1", "target": "queued",
	})
	if code != 200 || r1["overflowed"] != false {
		t.Fatalf("create task A failed: %d %+v", code, r1)
	}
	tidA := r1["task"].(map[string]any)["task_id"].(string)

	code, r2 := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks", map[string]any{
		"title": "队列任务B", "prompt": "check B", "cwd": "@demo", "role": "dev1", "priority": "P0", "target": "queued",
	})
	if code != 200 || r2["overflowed"] != true {
		t.Fatalf("expected task B to overflow into backlog, got %d %+v", code, r2)
	}
	tidB := r2["task"].(map[string]any)["task_id"].(string)

	// 3. Explicit enqueue of B while queue is full must return 409 Conflict.
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{
		"task_id": tidB, "action": "enqueue",
	}); c != http.StatusConflict {
		t.Fatalf("expected 409 on full queue enqueue, got %d", c)
	}

	// 4. Defer A -> backlog, enqueue B -> queued, edit & delete A.
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": tidA, "action": "defer"}); c != 200 {
		t.Fatalf("defer A failed: %d", c)
	}
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": tidB, "action": "enqueue"}); c != 200 {
		t.Fatalf("enqueue B failed: %d", c)
	}
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": tidA, "action": "delete"}); c != 200 {
		t.Fatalf("delete A failed: %d", c)
	}

	// 5. GET /api/queue reflects final clean state.
	code, snap := doQueueJSON(t, h, tok, http.MethodGet, "/api/queue", nil)
	if code != 200 || len(snap["queued"].([]any)) != 1 || len(snap["backlog"].([]any)) != 0 {
		t.Fatalf("unexpected final /api/queue snapshot: %d %+v", code, snap)
	}
}
