// Author: xiaolicheng
package studio

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func TestV17HardeningEndpoints(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.PersonaURL = "http://127.0.0.1:1" // offline persona -> verify standalone resilience
	vault, err := secrets.New(filepath.Join(home, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer("v1.7.0-test", cfg, vault, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var rBody *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rBody = bytes.NewReader(b)
		} else {
			rBody = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://127.0.0.1:18770"+path, rBody)
		req.Host = "127.0.0.1:18770"
		req.Header.Set("X-Studio-Token", srv.SessionToken())
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 1. Outbox unknown guard: unforced retry returns 409, mark_verified succeeds.
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID: "obx_u1", IdempotencyKey: "k-u1", Lane: "digest", Op: "send_card", TargetID: "chat-1",
		Card: map[string]any{"schema": "2.0"},
	})
	_ = st.MarkOutboxUnknown("obx_u1", "om_u1", "timeout")
	wUnforced := do(http.MethodPost, "/api/outbox/action", map[string]any{"id": "obx_u1", "action": "retry"})
	if wUnforced.Code != http.StatusConflict {
		t.Fatalf("expected 409 for unforced unknown retry, got %d: %s", wUnforced.Code, wUnforced.Body.String())
	}
	wMark := do(http.MethodPost, "/api/outbox/action", map[string]any{"id": "obx_u1", "action": "mark_verified"})
	if wMark.Code != http.StatusOK {
		t.Fatalf("expected 200 for mark_verified, got %d: %s", wMark.Code, wMark.Body.String())
	}
	if cur, _ := st.GetOutbox("obx_u1"); cur.State != "verified" {
		t.Fatalf("expected state=verified after mark_verified, got %q", cur.State)
	}

	// 2. Digest save (token goes to vault, never echoed) + dry-run preview.
	wSave := do(http.MethodPost, "/api/digest", map[string]any{
		"action":              "save",
		"morning_time":        "09:30",
		"evening_time":        "19:30",
		"catchup_window_min":  90,
		"yunxiao_enabled":     false,
		"yunxiao_org_id":      "org_demo",
		"yunxiao_assignee_id": "user_demo",
		"yunxiao_token":       "pt-demo-secret-1234567890",
	})
	if wSave.Code != http.StatusOK {
		t.Fatalf("digest save failed: %d %s", wSave.Code, wSave.Body.String())
	}
	if bytes.Contains(wSave.Body.Bytes(), []byte("pt-demo-secret")) {
		t.Fatalf("digest save must NEVER echo plaintext token")
	}
	wGet := do(http.MethodGet, "/api/digest", nil)
	if wGet.Code != http.StatusOK || bytes.Contains(wGet.Body.Bytes(), []byte("pt-demo-secret")) {
		t.Fatalf("digest GET failed or leaked token: %d %s", wGet.Code, wGet.Body.String())
	}
	wPrev := do(http.MethodPost, "/api/digest", map[string]any{"action": "preview", "slot": "morning"})
	if wPrev.Code != http.StatusOK || !bytes.Contains(wPrev.Body.Bytes(), []byte(`"byte_size"`)) {
		t.Fatalf("digest preview failed: %d %s", wPrev.Code, wPrev.Body.String())
	}
	// Send without confirmed=true must fail with 400.
	wSendNoConf := do(http.MethodPost, "/api/digest", map[string]any{"action": "send", "slot": "morning"})
	if wSendNoConf.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when confirmed omitted, got %d", wSendNoConf.Code)
	}

	// 3. Codex pool add + get + reset (legacy endpoint) + unified 4-provider /api/account-pool E2E & secrecy.
	wCP := do(http.MethodPost, "/api/codex-pool", map[string]any{"action": "add", "account_id": "acc1", "label": "备号1", "home": filepath.Join(home, "codex-a")})
	if wCP.Code != http.StatusOK {
		t.Fatalf("codex pool add failed: %d %s", wCP.Code, wCP.Body.String())
	}
	wCPReset := do(http.MethodPost, "/api/codex-pool", map[string]any{"action": "reset", "account_id": "all"})
	if wCPReset.Code != http.StatusOK {
		t.Fatalf("codex pool reset failed: %d %s", wCPReset.Code, wCPReset.Body.String())
	}

	// Unified /api/account-pool: verify codex synced + add GLM key (vault-only, zero plaintext) + strategy switch + remove.
	wAPGet := do(http.MethodGet, "/api/account-pool", nil)
	if wAPGet.Code != http.StatusOK || !bytes.Contains(wAPGet.Body.Bytes(), []byte(`"acc1"`)) || !bytes.Contains(wAPGet.Body.Bytes(), []byte(`"glm"`)) {
		t.Fatalf("account-pool GET failed or missing synced codex/glm: %d %s", wAPGet.Code, wAPGet.Body.String())
	}
	glmKey := "zhipu-super-secret-key-998877"
	wAPAdd := do(http.MethodPost, "/api/account-pool", map[string]any{
		"action": "add", "provider": "glm", "account_id": "glm-b2", "label": "GLM 备号2", "api_key": glmKey, "model": "glm-5.4", "launcher": "glm-2",
	})
	if wAPAdd.Code != http.StatusOK || bytes.Contains(wAPAdd.Body.Bytes(), []byte(glmKey)) {
		t.Fatalf("account-pool GLM add failed or leaked key: %d %s", wAPAdd.Code, wAPAdd.Body.String())
	}
	cfgRaw, _ := os.ReadFile(filepath.Join(home, "config.json"))
	if bytes.Contains(cfgRaw, []byte(glmKey)) {
		t.Fatalf("GLM plaintext key leaked into config.json")
	}
	if gotKey, err := vault.Get("pool_glm_glm-b2_key"); err != nil || gotKey != glmKey {
		t.Fatalf("expected GLM key stored in encrypted vault, got err=%v", err)
	}
	wAPStrat := do(http.MethodPost, "/api/account-pool", map[string]any{"action": "set_strategy", "provider": "glm", "strategy": "round_robin"})
	if wAPStrat.Code != http.StatusOK || !bytes.Contains(wAPStrat.Body.Bytes(), []byte(`"round_robin"`)) {
		t.Fatalf("account-pool set_strategy failed: %d %s", wAPStrat.Code, wAPStrat.Body.String())
	}
	wAPDis := do(http.MethodPost, "/api/account-pool", map[string]any{"action": "set_enabled", "provider": "glm", "account_id": "glm-b2", "enabled": false})
	if wAPDis.Code != http.StatusOK || !bytes.Contains(wAPDis.Body.Bytes(), []byte(`"disabled":1`)) {
		t.Fatalf("account-pool set_enabled failed: %d %s", wAPDis.Code, wAPDis.Body.String())
	}
	wAPRem := do(http.MethodPost, "/api/account-pool", map[string]any{"action": "remove", "provider": "glm", "account_id": "glm-b2"})
	if wAPRem.Code != http.StatusOK {
		t.Fatalf("account-pool remove failed: %d %s", wAPRem.Code, wAPRem.Body.String())
	}
	if gotKey, err := vault.Get("pool_glm_glm-b2_key"); err == nil && gotKey != "" {
		t.Fatalf("expected GLM vault key deleted on account remove")
	}

	// 4. Models failover status + policy save + evaluate.
	wFO := do(http.MethodPost, "/api/models/failover", map[string]any{
		"action": "save_policy", "min_dwell_min": 60, "recovery_pct": 25, "backup_mode": "codex",
	})
	if wFO.Code != http.StatusOK {
		t.Fatalf("failover save_policy failed: %d %s", wFO.Code, wFO.Body.String())
	}
	wFOEval := do(http.MethodPost, "/api/models/failover", map[string]any{"action": "evaluate"})
	if wFOEval.Code != http.StatusOK {
		t.Fatalf("failover evaluate failed: %d %s", wFOEval.Code, wFOEval.Body.String())
	}

	// 5. Archive stats GET + standalone second-review on S-tier temp git repo (zero LLM call).
	wArch := do(http.MethodGet, "/api/archive", nil)
	if wArch.Code != http.StatusOK {
		t.Fatalf("archive GET failed: %d %s", wArch.Code, wArch.Body.String())
	}

	repo := t.TempDir()
	gitRun := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitRun("init")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
	gitRun("add", ".")
	gitRun("commit", "-m", "init")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello world\n"), 0o644)

	wSR := do(http.MethodPost, "/api/second-review", map[string]any{"repo": repo})
	if wSR.Code != http.StatusOK || !bytes.Contains(wSR.Body.Bytes(), []byte(`"skipped_by_tier":true`)) {
		t.Fatalf("second-review S-tier failed: %d %s", wSR.Code, wSR.Body.String())
	}

	// 6. v1.8 execution policy GET + POST + invalid mode rejection.
	wExGet := do(http.MethodGet, "/api/execution", nil)
	if wExGet.Code != http.StatusOK || !bytes.Contains(wExGet.Body.Bytes(), []byte(`"standalone_providers"`)) {
		t.Fatalf("execution GET failed: %d %s", wExGet.Code, wExGet.Body.String())
	}
	wExBad := do(http.MethodPost, "/api/execution", map[string]any{"mode": "invalid_mode"})
	if wExBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid execution mode, got %d", wExBad.Code)
	}
	wExSave := do(http.MethodPost, "/api/execution", map[string]any{
		"mode": "standalone", "auto_handoff": true, "max_handoffs": 3, "standalone_allow_write": false,
	})
	if wExSave.Code != http.StatusOK || !bytes.Contains(wExSave.Body.Bytes(), []byte(`"mode":"standalone"`)) {
		t.Fatalf("execution POST save failed: %d %s", wExSave.Code, wExSave.Body.String())
	}
}
