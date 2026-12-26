// Author: xiaolicheng
package persona

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

const DefaultHubURL = "http://127.0.0.1:18660"

var slotPortRe = regexp.MustCompile(`-(\d{2,5})\.sock$`)

// HubDiscovery summarizes dynamically discovered Persona Hub runtime endpoints (never hardcoding 18660).
type HubDiscovery struct {
	URL            string   `json:"url"`
	Source         string   `json:"source"` // env | hub.json | config | run_sock | default
	Online         bool     `json:"online"`
	Installed      bool     `json:"installed"`
	PersonadPath   string   `json:"personad_path,omitempty"`
	PublicURL      string   `json:"public_url,omitempty"`
	Candidates     []string `json:"candidates,omitempty"`
	HubConfigFound bool     `json:"hub_config_found"`
}

// NormalizeListenToLoopbackURL converts hub.json listen strings like ":18660", "0.0.0.0:19000",
// "[::]:18662", "127.0.0.1:18660", or "http://127.0.0.1:18660" into a safe loopback HTTP URL.
func NormalizeListenToLoopbackURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" {
			return "", false
		}
		host := strings.ToLower(u.Hostname())
		if u.Scheme == "http" && host != "127.0.0.1" && host != "localhost" && host != "::1" {
			return "", false
		}
		return strings.TrimRight(u.String(), "/"), true
	}
	if strings.HasPrefix(s, ":") {
		portStr := strings.TrimPrefix(s, ":")
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 && p <= 65535 {
			return fmt.Sprintf("http://127.0.0.1:%d", p), true
		}
		return "", false
	}
	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		return "", false
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 || p > 65535 {
		return "", false
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || h == "0.0.0.0" || h == "::" || h == "*" || h == "localhost" {
		h = "127.0.0.1"
	}
	if h != "127.0.0.1" && h != "::1" {
		return "", false
	}
	if h == "::1" {
		return fmt.Sprintf("http://[::1]:%d", p), true
	}
	return fmt.Sprintf("http://127.0.0.1:%d", p), true
}

func resolvePersonaHome(personaHome string) string {
	h := config.ExpandHome(strings.TrimSpace(personaHome))
	if h != "" {
		return h
	}
	return config.ExpandHome("~/.persona")
}

// ResolvePersonadPath locates the local personad binary inside personaHome or PATH.
func ResolvePersonadPath(personaHome string) string {
	home := resolvePersonaHome(personaHome)
	bin := "personad"
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if home != "" {
		cand := filepath.Join(home, "bin", bin)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	if p, err := exec.LookPath(bin); err == nil && p != "" {
		return p
	}
	return ""
}

// ReadHubConfigEndpoints extracts the local listen URL and optional public_url from ~/.persona/hub.json.
func ReadHubConfigEndpoints(personaHome string) (listenURL, publicURL string, found bool) {
	home := resolvePersonaHome(personaHome)
	if home == "" {
		return "", "", false
	}
	raw, err := os.ReadFile(filepath.Join(home, "hub.json"))
	if err != nil {
		return "", "", false
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return "", "", false
	}
	found = true
	if ls, ok := obj["listen"].(string); ok {
		if norm, ok2 := NormalizeListenToLoopbackURL(ls); ok2 {
			listenURL = norm
		}
	}
	if pub, ok := obj["public_url"].(string); ok {
		pub = strings.TrimRight(strings.TrimSpace(pub), "/")
		if u, err := url.Parse(pub); err == nil && (u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) && u.Hostname() != "" {
			publicURL = pub
		}
	}
	return listenURL, publicURL, found
}

// ResolveHubURL resolves the best Persona Hub URL without hardcoding port 18660.
// Priority: PERSONA_HUB_URL env -> ~/.persona/hub.json listen -> configuredURL -> DefaultHubURL.
func ResolveHubURL(personaHome, configuredURL string) (resolvedURL, source string) {
	if envURL := strings.TrimSpace(os.Getenv("PERSONA_HUB_URL")); envURL != "" {
		if norm, ok := NormalizeListenToLoopbackURL(envURL); ok {
			return norm, "env"
		}
	}
	if hubURL, _, found := ReadHubConfigEndpoints(personaHome); found && hubURL != "" {
		// If user explicitly configured a non-default URL (e.g. remote HTTPS hub), honor it.
		cfgTrim := strings.TrimRight(strings.TrimSpace(configuredURL), "/")
		if cfgTrim != "" && cfgTrim != DefaultHubURL {
			if norm, ok := NormalizeListenToLoopbackURL(cfgTrim); ok {
				return norm, "config"
			}
		}
		return hubURL, "hub.json"
	}
	if norm, ok := NormalizeListenToLoopbackURL(configuredURL); ok {
		return norm, "config"
	}
	return DefaultHubURL, "default"
}

// discoverRunSockURLs inspects ~/.persona/run/slot-*-<port>.sock for active dynamic ports.
func discoverRunSockURLs(personaHome string) []string {
	home := resolvePersonaHome(personaHome)
	if home == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(home, "run"))
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, ent := range entries {
		m := slotPortRe.FindStringSubmatch(ent.Name())
		if len(m) != 2 {
			continue
		}
		p, err := strconv.Atoi(m[1])
		if err != nil || p <= 0 || p > 65535 {
			continue
		}
		u := fmt.Sprintf("http://127.0.0.1:%d", p)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// ProbeHub dynamically discovers and actively probes the live Persona Hub endpoint.
func ProbeHub(ctx context.Context, personaHome, configuredURL string) HubDiscovery {
	resolved, src := ResolveHubURL(personaHome, configuredURL)
	hubListen, pubURL, hubFound := ReadHubConfigEndpoints(personaHome)
	personadPath := ResolvePersonadPath(personaHome)

	type cand struct {
		u   string
		src string
	}
	var cands []cand
	seen := map[string]bool{}
	add := func(u, s string) {
		u = strings.TrimRight(strings.TrimSpace(u), "/")
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		cands = append(cands, cand{u: u, src: s})
	}
	add(resolved, src)
	if hubListen != "" {
		add(hubListen, "hub.json")
	}
	if norm, ok := NormalizeListenToLoopbackURL(configuredURL); ok {
		add(norm, "config")
	}
	for _, sockURL := range discoverRunSockURLs(personaHome) {
		add(sockURL, "run_sock")
	}
	add(DefaultHubURL, "default")

	candList := make([]string, 0, len(cands))
	for _, c := range cands {
		candList = append(candList, c.u)
	}

	disc := HubDiscovery{
		URL:            resolved,
		Source:         src,
		Installed:      hubFound || personadPath != "",
		PersonadPath:   personadPath,
		PublicURL:      pubURL,
		Candidates:     candList,
		HubConfigFound: hubFound,
	}

	tok, _ := ResolveHubToken(personaHome)
	for _, c := range cands {
		// Security: NEVER send the local ~/.persona/hub.json master token to any non-loopback host.
		probeTok := ""
		if IsLoopbackURL(c.u) {
			probeTok = tok
		}
		if probePersonaEndpoint(ctx, c.u, probeTok) {
			disc.URL = c.u
			disc.Source = c.src
			disc.Online = true
			disc.Installed = true
			return disc
		}
	}
	return disc
}

func probePersonaEndpoint(ctx context.Context, baseURL, token string) bool {
	pctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v1/health", nil)
	if err != nil {
		return false
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-Persona-Client", "web/1")
	req.Header.Set("X-Persona-Client-Protocol", "2")
	req.Header.Set("X-Persona-Min-Hub-Protocol", "1")
	client := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   800 * time.Millisecond,
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// Persona Hub responds 200 (ok), 401/403 (auth required), or 409 (protocol version) on /api/v1/health;
	// random unrelated services typically return 404 or non-JSON errors.
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusConflict {
		return true
	}
	return false
}

// LarkSidebarAppLink builds the official desktop Lark/Feishu AppLink that opens targetURL inside the
// desktop client's left navigation bar (appCenter mode) without creating any Feishu web app.
// Never pass raw Persona tokens inside targetURL because targetURL is sent to applink.larksuite.com/feishu.cn.
func LarkSidebarAppLink(domain, targetURL string) string {
	target := strings.TrimSpace(targetURL)
	if target == "" {
		target = DefaultHubURL
	}
	if u, err := url.Parse(target); err == nil && u.Scheme != "" && u.Host != "" {
		if u.Path == "" && u.RawQuery == "" && u.Fragment == "" {
			target += "/"
		}
	} else if !strings.HasSuffix(target, "/") {
		target += "/"
	}
	host := "applink.larksuite.com"
	if strings.Contains(strings.ToLower(strings.TrimSpace(domain)), "feishu") {
		host = "applink.feishu.cn"
	}
	return "https://" + host + "/client/web_url/open?mode=appCenter&url=" + url.QueryEscape(target)
}

// IsLoopbackURL reports whether raw is an HTTP/HTTPS URL targeting localhost / 127.0.0.1 / ::1.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}
