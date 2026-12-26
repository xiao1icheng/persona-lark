// Author: xiaolicheng
package studio

import (
	"bytes"
	"context"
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

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// Regression for AV-10a/b: concurrent config.Save and cross-instance Vault.Set must succeed with 0 errors and 0 lost keys.
func TestAuditAV10_ConcurrentConfigSave_And_VaultSet_ZeroErrors(t *testing.T) {
	home := t.TempDir()
	var wg sync.WaitGroup
	var saveErrs atomic.Int32
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				cfg := config.Default(home)
				cfg.MaxConcurrent = (i % 4) + 1
				if _, err := config.Save(cfg); err != nil {
					saveErrs.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	if saveErrs.Load() != 0 {
		t.Fatalf("expected 0 concurrent config.Save errors, got %d", saveErrs.Load())
	}
	if _, err := config.Load(home); err != nil {
		t.Fatalf("config.Load after concurrent saves failed: %v", err)
	}

	vaultDir := filepath.Join(home, "secrets")
	v1, err := secrets.New(vaultDir, false)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := secrets.New(vaultDir, false)
	if err != nil {
		t.Fatal(err)
	}
	var vErrs atomic.Int32
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := v1.Set("k_one", "val_one_secret"); err != nil {
				vErrs.Add(1)
			}
			_ = v1.BackendName()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := v2.Set("k_two", "val_two_secret"); err != nil {
				vErrs.Add(1)
			}
			_ = v2.BackendName()
		}
	}()
	wg.Wait()
	if vErrs.Load() != 0 {
		t.Fatalf("expected 0 concurrent Vault.Set errors, got %d", vErrs.Load())
	}
	got1, err1 := v1.Get("k_one")
	got2, err2 := v1.Get("k_two")
	if err1 != nil || got1 != "val_one_secret" || err2 != nil || got2 != "val_two_secret" {
		t.Fatalf("vault lost keys under concurrent writes: k1=(%q,%v) k2=(%q,%v)", got1, err1, got2, err2)
	}
}

// Regression for AV-12b: ProbeHub must NEVER send local ~/.persona/hub.json token to non-loopback hosts.
func TestAuditAV12_ProbeHub_LoopbackOnlyMasterToken(t *testing.T) {
	if persona.IsLoopbackURL("https://evil.example.com:8443") {
		t.Fatalf("external https host must not be treated as loopback")
	}
	// Verify loopback host still receives local hub.json token cleanly.
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	pHome := t.TempDir()
	_ = os.WriteFile(filepath.Join(pHome, "hub.json"), []byte(`{"token":"LOCAL_LOOPBACK_ONLY"}`), 0o600)
	disc := persona.ProbeHub(context.Background(), pHome, srv.URL)
	if !disc.Online || gotAuth != "Bearer LOCAL_LOOPBACK_ONLY" {
		t.Fatalf("expected loopback ProbeHub online with auth, got online=%v auth=%q", disc.Online, gotAuth)
	}
}

// Regression for AV-13: concurrent /api/queue/settings and /api/config GET/POST must be 100% race-free under -race.
func TestAuditAV13_StudioServer_CfgDeepCopy_RaceFree(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	_, _ = config.Save(cfg)
	v, _ := secrets.New(filepath.Join(home, "secrets"), false)
	st, _ := store.Open(filepath.Join(home, "state.json"))
	srv, err := NewServer("v-test", cfg, v, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	tok := srv.SessionToken()

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			body, _ := json.Marshal(map[string]any{"max_concurrent": (i % 4) + 1, "max_queue_size": (i % 10) + 1})
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/queue/settings", bytes.NewReader(body))
			req.Header.Set("X-Studio-Token", tok)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			body, _ := json.Marshal(map[string]any{"workspaces": map[string]string{"default": home, "ws": home}})
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/config", bytes.NewReader(body))
			req.Header.Set("X-Studio-Token", tok)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/config", nil)
			req.Header.Set("X-Studio-Token", tok)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}()
	wg.Wait()

	// Also verify oversized POST (>4MB) is rejected cleanly by authed MaxBytesReader.
	huge := strings.Repeat("a", 5<<20)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/config", strings.NewReader(`{"prompt_template":"`+huge+`"}`))
	req.Header.Set("X-Studio-Token", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected oversized POST rejected with 400/413, got %d", resp.StatusCode)
	}
}

// Regression for AV-15: 20-way concurrent GET on single /open-persona nonce must issue exactly 1 token redirect.
func TestAuditAV15_PersonaHandoff_ExactlyOneTokenIssued(t *testing.T) {
	home := t.TempDir()
	personaHome := t.TempDir()
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer hubSrv.Close()
	_ = os.WriteFile(filepath.Join(personaHome, "hub.json"), []byte(`{"token":"HUB_TEST_TOKEN_123"}`), 0o600)

	cfg := config.Default(home)
	cfg.PersonaHome = personaHome
	cfg.PersonaURL = hubSrv.URL
	_, _ = config.Save(cfg)
	v, _ := secrets.New(filepath.Join(home, "secrets"), false)
	st, _ := store.Open(filepath.Join(home, "state.json"))
	srv, err := NewServer("v-test", cfg, v, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var issueCalls atomic.Int32
	srv.issuePersonaWebURL = func(_ context.Context, hubURL, _ string) (string, error) {
		issueCalls.Add(1)
		return hubURL + "/#token=jd_SingleUseWebToken999", nil
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	tok := srv.SessionToken()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/persona/handoff", bytes.NewReader([]byte(`{"target":"browser"}`)))
	req.Header.Set("X-Studio-Token", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var issued PersonaHandoffResponse
	_ = json.NewDecoder(resp.Body).Decode(&issued)
	resp.Body.Close()
	if !issued.OK || issued.HandoffURL == "" {
		t.Fatalf("handoff issue failed: %+v", issued)
	}

	uParsed, err := url.Parse(issued.HandoffURL)
	if err != nil {
		t.Fatal(err)
	}
	targetURL := ts.URL + uParsed.RequestURI()

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var tokenRedirects atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := noFollow.Get(targetURL)
			if err != nil {
				return
			}
			defer r.Body.Close()
			if strings.Contains(r.Header.Get("Location"), "#token=") {
				tokenRedirects.Add(1)
			}
		}()
	}
	wg.Wait()
	if issueCalls.Load() != 1 || tokenRedirects.Load() != 1 {
		t.Fatalf("expected exactly 1 token handoff under 20-way concurrency, got issueCalls=%d tokenRedirects=%d",
			issueCalls.Load(), tokenRedirects.Load())
	}
}
