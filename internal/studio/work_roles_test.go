// Author: xiaolicheng
package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func TestWorkRolesBidirectionalSyncAndQueueIntegration(t *testing.T) {
	// Mock Persona Hub /api/v1/model-roles preserving existing candidates & revision
	var mu sync.Mutex
	hubRevision := 12
	hubRoles := map[string]any{
		"dev1": map[string]any{
			"display_name": "技术 1",
			"launcher":     "agy@backup1",
			"model":        "gemini-4-neon-xhigh",
			"pipeline_kind": "implement",
			"candidates":   []map[string]any{{"launcher": "agy@backup1", "model": "gemini-4-neon-xhigh"}},
		},
		"arch": map[string]any{
			"display_name": "架构师 (Persona原生)",
			"launcher":     "codex",
			"model":        "gpt-6.3-astra",
			"readonly":     true,
		},
	}
	var putCount int
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/model-roles" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"revision":     hubRevision,
				"default_role": "dev1",
				"roles":        hubRoles,
			})
			return
		}
		if r.Method == http.MethodPut {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if rm, ok := payload["roles"].(map[string]any); ok {
				hubRoles = rm
			}
			hubRevision++
			putCount++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "revision": hubRevision})
		}
	}))
	defer hubSrv.Close()

	u, _ := url.Parse(hubSrv.URL)
	pHome := t.TempDir()
	hubCfg, _ := json.Marshal(map[string]any{"listen": ":" + u.Port(), "token": "mock-persona-tok"})
	_ = os.WriteFile(filepath.Join(pHome, "hub.json"), hubCfg, 0o600)

	sHome := t.TempDir()
	cfg := config.Default(sHome)
	cfg.PersonaHome = pHome
	cfg.PersonaURL = hubSrv.URL
	if _, err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	vault, _ := secrets.New(filepath.Join(sHome, "secrets"), true)
	st, _ := store.Open(filepath.Join(sHome, "state.json"))
	srv, err := NewServer("v2.5.0-test", cfg, vault, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	tok := srv.sessionToken

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://127.0.0.1:18770"+path, rdr)
		req.Host = "127.0.0.1:18770"
		req.Header.Set("X-Studio-Token", tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /api/work-roles merges native Persona custom role @arch into view
	rec := doReq(http.MethodGet, "/api/work-roles", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/work-roles failed: %d %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"id":"arch"`)) {
		t.Fatalf("expected Persona-native role @arch in merged response: %s", rec.Body.String())
	}

	// 2. Scale dev -> creates @dev5, syncs to Persona Hub, and inherits dev1 candidates
	rec = doReq(http.MethodPost, "/api/work-roles", map[string]any{"action": "scale", "group": "dev"})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"id":"dev5"`)) {
		t.Fatalf("scale dev failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	dev5Raw, ok := hubRoles["dev5"].(map[string]any)
	if !ok {
		mu.Unlock()
		t.Fatalf("expected @dev5 synced to Persona Hub roles, got keys=%v", hubRoles)
	}
	if dev5Raw["candidates"] == nil {
		mu.Unlock()
		t.Fatalf("expected @dev5 to inherit sibling dev candidates, got %+v", dev5Raw)
	}
	mu.Unlock()

	// 3. Add template @qa twice -> creates qa and qa2 without collision
	rec = doReq(http.MethodPost, "/api/work-roles", map[string]any{"action": "template", "template": "qa"})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"id":"qa"`)) {
		t.Fatalf("template qa failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/api/work-roles", map[string]any{"action": "template", "template": "qa"})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"id":"qa2"`)) {
		t.Fatalf("second template qa should produce qa2: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Add readonly template @dba and enqueue task for @dba -> queue preserves role & read_only=true
	rec = doReq(http.MethodPost, "/api/work-roles", map[string]any{"action": "template", "template": "dba"})
	if rec.Code != http.StatusOK {
		t.Fatalf("template dba failed: %d", rec.Code)
	}
	qRec := doReq(http.MethodPost, "/api/queue/tasks", map[string]any{
		"title":  "核查订单表索引",
		"prompt": "只读核查索引",
		"role":   "dba",
	})
	if qRec.Code != http.StatusOK {
		t.Fatalf("queue create with custom role dba failed: %d %s", qRec.Code, qRec.Body.String())
	}
	var qResp struct {
		Task struct {
			Role       string `json:"role"`
			RoleHandle string `json:"role_handle"`
			ReadOnly   bool   `json:"read_only"`
		} `json:"task"`
		AvailableRoles []map[string]any `json:"available_roles"`
	}
	if err := json.Unmarshal(qRec.Body.Bytes(), &qResp); err != nil {
		t.Fatal(err)
	}
	if qResp.Task.Role != "dba" || qResp.Task.RoleHandle != "dba" || !qResp.Task.ReadOnly {
		t.Fatalf("queue failed to preserve custom readonly role dba: %+v", qResp.Task)
	}
	foundDev5 := false
	for _, ar := range qResp.AvailableRoles {
		if ar["id"] == "dev5" {
			foundDev5 = true
			break
		}
	}
	if !foundDev5 {
		t.Fatalf("expected custom role dev5 in queue available_roles, got %+v", qResp.AvailableRoles)
	}

	// 5. Delete @qa2 removes it from both local config and Persona Hub
	rec = doReq(http.MethodPost, "/api/work-roles", map[string]any{"action": "delete", "id": "qa2"})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete qa2 failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	_, stillThere := hubRoles["qa2"]
	mu.Unlock()
	if stillThere {
		t.Fatal("expected qa2 deleted from Persona Hub")
	}

	// 6. Adversarial: deleting main must fail 400
	rec = doReq(http.MethodPost, "/api/work-roles", map[string]any{"action": "delete", "id": "main"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting protected main, got %d", rec.Code)
	}
}

func TestListenAndServeFallsForwardWhenPortOccupied(t *testing.T) {
	// Occupy a loopback port intentionally
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	busyPort := blocker.Addr().(*net.TCPAddr).Port

	sHome := t.TempDir()
	cfg := config.Default(sHome)
	vault, _ := secrets.New(filepath.Join(sHome, "secrets"), true)
	st, _ := store.Open(filepath.Join(sHome, "state.json"))
	srv, err := NewServer("v2.5.0-test", cfg, vault, st, "", "")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	actualAddr, err := srv.ListenAndServe(ctx, busyPort)
	if err != nil {
		t.Fatalf("ListenAndServe should fall forward when port %d is busy, got err: %v", busyPort, err)
	}
	if actualAddr == blocker.Addr().String() {
		t.Fatalf("expected fallback port distinct from occupied %s", blocker.Addr().String())
	}

	// Verify studio-runtime.json recorded the actual dynamic URL
	raw, err := os.ReadFile(filepath.Join(sHome, "studio-runtime.json"))
	if err != nil {
		t.Fatalf("studio-runtime.json missing: %v", err)
	}
	if !bytes.Contains(raw, []byte("http://"+actualAddr)) {
		t.Fatalf("studio-runtime.json did not record dynamic addr %s: %s", actualAddr, string(raw))
	}
}
