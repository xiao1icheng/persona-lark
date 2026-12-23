// Author: xiaolicheng
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/studio"
)

func TestPersonaLoginBrowserAndCopyAutoIssue(t *testing.T) {
	home := t.TempDir()
	openedURL := ""
	deps := personaLoginDeps{
		probeHub: func(context.Context, string, string) persona.HubDiscovery {
			return persona.HubDiscovery{URL: "http://127.0.0.1:19888", Source: "hub.json", Online: true, Installed: true}
		},
		resolveHubToken: func(string) (string, error) { return "master-tok", nil },
		issueWebURL: func(_ context.Context, _, hubURL, devName string) (string, string, error) {
			if devName == "" {
				t.Error("expected non-empty device name")
			}
			return hubURL + "/#token=jd_browser_secret_abc", "dev_b1", nil
		},
		openURL: func(rawURL string) error {
			openedURL = rawURL
			return nil
		},
	}

	// 1. --target browser --open auto-issues jd_ token and opens browser URL directly.
	var out bytes.Buffer
	if err := runPersonaLoginWithIO(context.Background(), []string{"--home", home, "--target", "browser", "--open", "--json"}, &out, deps); err != nil {
		t.Fatalf("browser login failed: %v", err)
	}
	var rep PersonaLoginReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("parse json: %v (%s)", err, out.String())
	}
	if !rep.OK || !rep.AutoLogin || !rep.Opened || openedURL != "http://127.0.0.1:19888/#token=jd_browser_secret_abc" {
		t.Fatalf("unexpected browser report: %+v opened=%q", rep, openedURL)
	}

	// 2. --target copy outputs strictly one clean login URL line (safe for pbcopy / Clipboard).
	out.Reset()
	if err := runPersonaLoginWithIO(context.Background(), []string{"--home", home, "--target", "copy"}, &out, deps); err != nil {
		t.Fatalf("copy login failed: %v", err)
	}
	gotCopy := strings.TrimSpace(out.String())
	if gotCopy != "http://127.0.0.1:19888/#token=jd_browser_secret_abc" {
		t.Fatalf("expected single clean URL line, got %q", out.String())
	}

	// 3. Adversarial: audit log in state.json must NEVER record the raw jd_ token.
	stateRaw, err := os.ReadFile(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stateRaw), "jd_browser_secret_abc") || strings.Contains(string(stateRaw), "master-tok") {
		t.Fatalf("token leaked into state.json audit log!")
	}
}

func TestPersonaLoginLarkViaStudioAndTempHandoff(t *testing.T) {
	home := t.TempDir()

	// Scenario A: Studio daemon is running -> instant non-blocking safe AppLink handoff.
	var openedAppLink string
	depsStudio := personaLoginDeps{
		probeHub: func(context.Context, string, string) persona.HubDiscovery {
			return persona.HubDiscovery{URL: "http://127.0.0.1:18660", Source: "hub.json", Online: true, Installed: true}
		},
		createHandoff: func(context.Context, string, string, string, string) (*studio.PersonaHandoffResponse, bool, error) {
			return &studio.PersonaHandoffResponse{
				OK:         true,
				HubURL:     "http://127.0.0.1:18660",
				HandoffURL: "http://127.0.0.1:18770/open-persona?nonce=nonce123",
				AppLink:    persona.LarkSidebarAppLink("larksuite.com", "http://127.0.0.1:18770/open-persona?nonce=nonce123"),
			}, true, nil
		},
		openURL: func(raw string) error {
			openedAppLink = raw
			return nil
		},
	}
	var out bytes.Buffer
	if err := runPersonaLoginWithIO(context.Background(), []string{"--home", home, "--target", "lark", "--open", "--json"}, &out, depsStudio); err != nil {
		t.Fatalf("studio lark handoff failed: %v", err)
	}
	var rep PersonaLoginReport
	_ = json.Unmarshal(out.Bytes(), &rep)
	if !rep.OK || rep.Mode != "studio_handoff" || !rep.AutoLogin || !rep.Opened || !strings.Contains(openedAppLink, "open-persona") {
		t.Fatalf("unexpected studio_handoff report: %+v opened=%q", rep, openedAppLink)
	}

	// Scenario B: Studio daemon NOT running (brand-new install!) -> ephemeral 127.0.0.1 one-time handoff listener.
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var gotLoc1, gotLoc2 string
	var headStatus int
	simDone := make(chan struct{})
	depsTemp := personaLoginDeps{
		probeHub: func(context.Context, string, string) persona.HubDiscovery {
			return persona.HubDiscovery{URL: "http://127.0.0.1:19123", Source: "hub.json", Online: true, Installed: true}
		},
		createHandoff: func(context.Context, string, string, string, string) (*studio.PersonaHandoffResponse, bool, error) {
			return nil, false, nil // Studio not running
		},
		resolveHubToken: func(string) (string, error) { return "master-tok", nil },
		issueWebURL: func(_ context.Context, _, hubURL, _ string) (string, string, error) {
			return hubURL + "/#token=jd_temp_lark_cred", "dev_t1", nil
		},
		openURL: func(appLink string) error {
			// Verify zero credential inside applink.larksuite.com query!
			if strings.Contains(appLink, "jd_") || strings.Contains(appLink, "master-tok") {
				return errors.New("credential leaked into applink")
			}
			u, err := url.Parse(appLink)
			if err != nil {
				return err
			}
			localTarget := u.Query().Get("url")
			// Simulate Lark WebView: HEAD prefetch + first GET + replay GET.
			go func() {
				defer close(simDone)
				reqH, _ := http.NewRequest(http.MethodHead, localTarget, nil)
				if rH, e := noRedirect.Do(reqH); e == nil {
					headStatus = rH.StatusCode
					rH.Body.Close()
				}
				if r1, e := noRedirect.Get(localTarget); e == nil {
					gotLoc1 = r1.Header.Get("Location")
					r1.Body.Close()
				}
				if r2, e := noRedirect.Get(localTarget); e == nil {
					gotLoc2 = r2.Header.Get("Location")
					r2.Body.Close()
				}
			}()
			return nil
		},
	}
	out.Reset()
	if err := runPersonaLoginWithIO(context.Background(), []string{"--home", home, "--target", "lark", "--open", "--timeout", "10", "--json"}, &out, depsTemp); err != nil {
		t.Fatalf("temp lark handoff failed: %v", err)
	}
	<-simDone
	var repTemp PersonaLoginReport
	_ = json.Unmarshal(out.Bytes(), &repTemp)
	if !repTemp.OK || repTemp.Mode != "temp_handoff" || !repTemp.AutoLogin || headStatus != http.StatusOK {
		t.Fatalf("unexpected temp_handoff result: rep=%+v headStatus=%d", repTemp, headStatus)
	}
	if gotLoc1 != "http://127.0.0.1:19123/#token=jd_temp_lark_cred" {
		t.Fatalf("first GET should redirect to auto-login URL, got %q", gotLoc1)
	}
	if gotLoc2 != "http://127.0.0.1:19123/" {
		t.Fatalf("replay GET must redirect safely to bare hub URL, got %q", gotLoc2)
	}

	// Scenario C: Remote hub without local hub.json -> graceful fallback with explicit anti-applink tip.
	depsRemote := personaLoginDeps{
		probeHub: func(context.Context, string, string) persona.HubDiscovery {
			return persona.HubDiscovery{URL: "https://remote-hub.example.com", Source: "config", Online: true}
		},
		createHandoff: func(context.Context, string, string, string, string) (*studio.PersonaHandoffResponse, bool, error) {
			return nil, false, nil
		},
		resolveHubToken: func(string) (string, error) { return "", errors.New("not found") },
	}
	out.Reset()
	if err := runPersonaLoginWithIO(context.Background(), []string{"--home", home, "--target", "lark", "--json"}, &out, depsRemote); err != nil {
		t.Fatalf("remote lark fallback failed: %v", err)
	}
	var repRem PersonaLoginReport
	_ = json.Unmarshal(out.Bytes(), &repRem)
	if !repRem.OK || repRem.Mode != "fallback_bare" || repRem.AutoLogin || !strings.Contains(repRem.FallbackTip, "applink.larksuite.com") {
		t.Fatalf("unexpected remote fallback report: %+v", repRem)
	}
}
