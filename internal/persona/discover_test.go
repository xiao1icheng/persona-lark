// Author: xiaolicheng
package persona

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeListenToLoopbackURLAndSSRFGuard(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{":18660", "http://127.0.0.1:18660", true},
		{":19888", "http://127.0.0.1:19888", true},
		{"0.0.0.0:18662", "http://127.0.0.1:18662", true},
		{"[::]:18665", "http://127.0.0.1:18665", true},
		{"127.0.0.1:19000", "http://127.0.0.1:19000", true},
		{"http://localhost:19100/", "http://localhost:19100", true},
		{"https://hub.example.com/", "https://hub.example.com", true},
		// Adversarial: non-loopback plain HTTP must be rejected
		{"http://198.51.100.10:18660", "", false},
		{"http://evil.example.com:18660", "", false},
		{"not-a-port", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeListenToLoopbackURL(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("NormalizeListenToLoopbackURL(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestProbeHubDynamicNonDefaultPort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"version":"0.26.0"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	pHome := t.TempDir()
	hubJSON, _ := json.Marshal(map[string]any{
		"listen": ":" + u.Port(),
		"token":  "test-hub-tok-123",
	})
	if err := os.WriteFile(filepath.Join(pHome, "hub.json"), hubJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PERSONA_HUB_URL", "")

	// Even though configuredURL is still hardcoded default 18660, ProbeHub MUST discover the dynamic port from hub.json.
	disc := ProbeHub(context.Background(), pHome, DefaultHubURL)
	if !disc.Online || disc.Source != "hub.json" || disc.URL != "http://127.0.0.1:"+u.Port() {
		t.Fatalf("expected dynamic hub discovery on port %s, got %+v", u.Port(), disc)
	}

	// Verify Lark & Feishu desktop sidebar AppLinks use dynamic discovered URL
	larkLink := LarkSidebarAppLink("larksuite.com", disc.URL)
	if !strings.HasPrefix(larkLink, "https://applink.larksuite.com/client/web_url/open?mode=appCenter&url=") || !strings.Contains(larkLink, u.Port()) {
		t.Fatalf("unexpected Lark sidebar applink: %s", larkLink)
	}
	feishuLink := LarkSidebarAppLink("feishu.cn", disc.URL)
	if !strings.HasPrefix(feishuLink, "https://applink.feishu.cn/client/web_url/open?mode=appCenter&url=") || !strings.Contains(feishuLink, u.Port()) {
		t.Fatalf("unexpected Feishu sidebar applink: %s", feishuLink)
	}
}
