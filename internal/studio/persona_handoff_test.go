// Author: xiaolicheng
package studio

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func TestPersonaHandoffEndToEndAndAdversarial(t *testing.T) {
	const masterKey = "hub-master-key-must-never-leak-8888"
	var issuedCount int32

	mockHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"version":"0.26.0"}`))
		case "/api/v1/auth/tokens":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+masterKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			atomic.AddInt32(&issuedCount, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"dev_lark_1","name":"Persona Lark · Lark 侧边栏","token":"jd_single_use_web_cred_999"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockHub.Close()

	hubU, _ := url.Parse(mockHub.URL)
	pHome := t.TempDir()
	hubJSON, _ := json.Marshal(map[string]any{
		"listen": ":" + hubU.Port(),
		"token":  masterKey,
	})
	if err := os.WriteFile(filepath.Join(pHome, "hub.json"), hubJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PERSONA_HUB_URL", "")

	studioHome := t.TempDir()
	cfg := config.Default(studioHome)
	cfg.PersonaHome = pHome
	cfg.PersonaURL = "http://127.0.0.1:" + hubU.Port()
	cfg.CommandBot.Domain = "larksuite.com"
	vault, err := secrets.New(filepath.Join(studioHome, "secrets"), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(studioHome, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer("v2.5.0-test", cfg, vault, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// 1. Adversarial: unauthenticated POST /api/persona/handoff must fail 401.
	reqUnauth, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/persona/handoff", bytes.NewBufferString(`{"target":"lark"}`))
	respUnauth, err := noRedirect.Do(reqUnauth)
	if err != nil {
		t.Fatal(err)
	}
	respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated handoff creation, got %d", respUnauth.StatusCode)
	}

	// 2. Authenticated creation succeeds and NEVER leaks masterKey or jd_ token into applink.
	reqCreate, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/persona/handoff", bytes.NewBufferString(`{"target":"lark","domain":"larksuite.com"}`))
	reqCreate.Header.Set("X-Studio-Token", srv.SessionToken())
	respCreate, err := noRedirect.Do(reqCreate)
	if err != nil {
		t.Fatal(err)
	}
	var hResp PersonaHandoffResponse
	if err := json.NewDecoder(respCreate.Body).Decode(&hResp); err != nil {
		t.Fatal(err)
	}
	respCreate.Body.Close()
	if respCreate.StatusCode != http.StatusOK || !hResp.OK || hResp.HandoffURL == "" || hResp.AppLink == "" {
		t.Fatalf("expected 200 handoff response, got status=%d resp=%+v", respCreate.StatusCode, hResp)
	}
	if strings.Contains(hResp.AppLink, masterKey) || strings.Contains(hResp.AppLink, "jd_") || strings.Contains(hResp.HandoffURL, masterKey) {
		t.Fatalf("credential leaked into applink/handoffURL: %+v", hResp)
	}
	if atomic.LoadInt32(&issuedCount) != 0 {
		t.Fatalf("web token must not be minted before nonce consumption, got count=%d", issuedCount)
	}
	// Verify applink wraps exact handoff URL without corrupting query string.
	parsedApp, err := url.Parse(hResp.AppLink)
	if err != nil || parsedApp.Query().Get("url") != hResp.HandoffURL {
		t.Fatalf("applink url param mismatch: got=%q want=%q", parsedApp.Query().Get("url"), hResp.HandoffURL)
	}

	// 3. Adversarial: HEAD prefetch must return 200 and NOT consume the nonce.
	reqHead, _ := http.NewRequest(http.MethodHead, hResp.HandoffURL, nil)
	respHead, err := noRedirect.Do(reqHead)
	if err != nil {
		t.Fatal(err)
	}
	respHead.Body.Close()
	if respHead.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for HEAD prefetch, got %d", respHead.StatusCode)
	}
	if atomic.LoadInt32(&issuedCount) != 0 {
		t.Fatalf("HEAD request must not consume nonce or issue token")
	}

	// 4. Adversarial: concurrent double-GET race on the same nonce — strictly 1 winner gets #token=jd_...,
	// loser falls back safely to bare hub URL with zero token.
	var wg sync.WaitGroup
	locs := make([]string, 2)
	statuses := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, e := noRedirect.Get(hResp.HandoffURL)
			if e != nil {
				t.Errorf("GET %d failed: %v", idx, e)
				return
			}
			defer r.Body.Close()
			statuses[idx] = r.StatusCode
			locs[idx] = r.Header.Get("Location")
		}(i)
	}
	wg.Wait()

	winners := 0
	fallbacks := 0
	expectedAuto := "http://127.0.0.1:" + hubU.Port() + "/#token=jd_single_use_web_cred_999"
	expectedBare := "http://127.0.0.1:" + hubU.Port() + "/"
	for i := 0; i < 2; i++ {
		if statuses[i] != http.StatusFound {
			t.Fatalf("expected 302 redirect on GET %d, got %d", i, statuses[i])
		}
		switch locs[i] {
		case expectedAuto:
			winners++
		case expectedBare:
			fallbacks++
		default:
			t.Fatalf("unexpected redirect location on GET %d: %q", i, locs[i])
		}
	}
	if winners != 1 || fallbacks != 1 {
		t.Fatalf("expected strictly 1 token winner and 1 bare fallback under concurrent race, got winners=%d fallbacks=%d locs=%v", winners, fallbacks, locs)
	}
	if atomic.LoadInt32(&issuedCount) != 1 {
		t.Fatalf("expected Persona /auth/tokens called exactly once, got %d", issuedCount)
	}

	// 5. Adversarial: forged/expired nonce safely redirects to bare hub URL (no token, no 404).
	respForge, err := noRedirect.Get(ts.URL + "/open-persona?nonce=forged-nonce-0000")
	if err != nil {
		t.Fatal(err)
	}
	respForge.Body.Close()
	if respForge.StatusCode != http.StatusFound || respForge.Header.Get("Location") != expectedBare {
		t.Fatalf("forged nonce must redirect cleanly to bare hub URL, got %d %q", respForge.StatusCode, respForge.Header.Get("Location"))
	}

	// 6. Adversarial: expired TTL nonce is rejected even if never consumed.
	now := time.Now()
	srv.handoffs.nowFn = func() time.Time { return now }
	expNonce, _, err := srv.handoffs.Issue("ExpiredTest", "http://127.0.0.1:"+hubU.Port())
	if err != nil {
		t.Fatal(err)
	}
	srv.handoffs.nowFn = func() time.Time { return now.Add(personaHandoffTTL + time.Second) }
	respExp, err := noRedirect.Get(ts.URL + "/open-persona?nonce=" + expNonce)
	if err != nil {
		t.Fatal(err)
	}
	respExp.Body.Close()
	if respExp.StatusCode != http.StatusFound || respExp.Header.Get("Location") != expectedBare {
		t.Fatalf("expired nonce must redirect cleanly to bare hub URL, got %d %q", respExp.StatusCode, respExp.Header.Get("Location"))
	}

	// 7. Adversarial: non-loopback Host header (DNS rebinding) blocked 403.
	reqEvil, _ := http.NewRequest(http.MethodGet, ts.URL+"/open-persona?nonce=abc", nil)
	reqEvil.Host = "evil.example.com"
	respEvil, err := noRedirect.Do(reqEvil)
	if err != nil {
		t.Fatal(err)
	}
	respEvil.Body.Close()
	if respEvil.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback host, got %d", respEvil.StatusCode)
	}
}
