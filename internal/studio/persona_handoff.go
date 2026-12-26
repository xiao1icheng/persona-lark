// Author: xiaolicheng
package studio

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
)

const (
	personaHandoffTTL        = 120 * time.Second
	personaHandoffMaxPending = 32
)

type personaHandoffTicket struct {
	DeviceName string
	HubURL     string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// personaHandoffStore tracks short-lived, single-use local nonces that let Lark's embedded browser
// open a clean loopback URL (without sending any Persona token to applink.larksuite.com) and then
// exchange that nonce strictly on 127.0.0.1 for a dedicated revocable jd_ web credential.
type personaHandoffStore struct {
	mu      sync.Mutex
	tickets map[string]personaHandoffTicket
	nowFn   func() time.Time
}

func newPersonaHandoffStore() *personaHandoffStore {
	return &personaHandoffStore{
		tickets: make(map[string]personaHandoffTicket),
		nowFn:   time.Now,
	}
}

func (h *personaHandoffStore) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn()
	}
	return time.Now()
}

func (h *personaHandoffStore) pruneLocked(now time.Time) {
	for k, v := range h.tickets {
		if !now.Before(v.ExpiresAt) {
			delete(h.tickets, k)
		}
	}
	for len(h.tickets) >= personaHandoffMaxPending {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range h.tickets {
			if oldestKey == "" || v.CreatedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.CreatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(h.tickets, oldestKey)
	}
}

func (h *personaHandoffStore) Issue(deviceName, hubURL string) (string, time.Time, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	nonce := hex.EncodeToString(buf)
	now := h.now()
	exp := now.Add(personaHandoffTTL)

	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(now)
	h.tickets[nonce] = personaHandoffTicket{
		DeviceName: strings.TrimSpace(deviceName),
		HubURL:     strings.TrimRight(strings.TrimSpace(hubURL), "/"),
		CreatedAt:  now,
		ExpiresAt:  exp,
	}
	return nonce, exp, nil
}

func (h *personaHandoffStore) Consume(nonce string) (personaHandoffTicket, bool) {
	key := strings.TrimSpace(nonce)
	if key == "" {
		return personaHandoffTicket{}, false
	}
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tickets[key]
	if !ok {
		return personaHandoffTicket{}, false
	}
	delete(h.tickets, key)
	if !now.Before(t.ExpiresAt) {
		return personaHandoffTicket{}, false
	}
	return t, true
}

// PersonaHandoffResponse is returned by POST /api/persona/handoff for local launchers/CLI.
type PersonaHandoffResponse struct {
	OK           bool   `json:"ok"`
	HubURL       string `json:"hub_url"`
	HandoffURL   string `json:"handoff_url"`
	AppLink      string `json:"applink"`
	ExpiresInSec int    `json:"expires_in_sec"`
	Error        string `json:"error,omitempty"`
}

// handlePersonaHandoffCreate creates a single-use local handoff URL and safe Lark AppLink.
// The returned AppLink points strictly to 127.0.0.1:<studio_port>/open-persona?nonce=<nonce>
// and never includes any Persona token.
func (s *Server) handlePersonaHandoffCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "仅支持 POST"})
		return
	}
	var req struct {
		Target     string `json:"target"`
		DeviceName string `json:"device_name"`
		Domain     string `json:"domain"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req)

	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	disc := persona.ProbeHub(r.Context(), cfg.PersonaHome, cfg.PersonaURL)
	if !disc.Online {
		writeJSON(w, http.StatusConflict, PersonaHandoffResponse{
			OK:     false,
			HubURL: disc.URL,
			Error:  fmt.Sprintf("未检测到在线的本机 Persona 基座（探测地址：%s），请先启动 Persona", disc.URL),
		})
		return
	}
	if _, err := persona.ResolveHubToken(cfg.PersonaHome); err != nil {
		writeJSON(w, http.StatusConflict, PersonaHandoffResponse{
			OK:     false,
			HubURL: disc.URL,
			Error:  "本机未找到 ~/.persona/hub.json 令牌；如连接他人部署的远程 Persona，请在已登录设备「设置 › 设备 › 连接新设备 › 浏览器」中拷贝登录链接",
		})
		return
	}

	devName := strings.TrimSpace(req.DeviceName)
	if devName == "" {
		if strings.EqualFold(strings.TrimSpace(req.Target), "browser") {
			devName = "Persona Lark · 浏览器"
		} else {
			devName = "Persona Lark · Lark 侧边栏"
		}
	}

	if s.handoffs == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "本地跳转管理器未初始化"})
		return
	}
	nonce, _, err := s.handoffs.Issue(devName, disc.URL)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "生成一次性跳转票据失败"})
		return
	}

	baseStudio := "http://" + r.Host
	if !persona.IsLoopbackURL(baseStudio) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "仅允许从本机回环地址签发跳转链接"})
		return
	}
	handoffURL := strings.TrimRight(baseStudio, "/") + "/open-persona?nonce=" + nonce

	dom := strings.TrimSpace(req.Domain)
	if dom == "" {
		dom = strings.TrimSpace(cfg.CommandBot.Domain)
	}
	if dom != "feishu.cn" && dom != "larksuite.com" {
		dom = "larksuite.com"
	}

	writeJSON(w, http.StatusOK, PersonaHandoffResponse{
		OK:           true,
		HubURL:       disc.URL,
		HandoffURL:   handoffURL,
		AppLink:      persona.LarkSidebarAppLink(dom, handoffURL),
		ExpiresInSec: int(personaHandoffTTL.Seconds()),
	})
}

// handleOpenPersona exchanges a single-use local nonce for a fresh revocable jd_ web token
// and redirects the browser to http://127.0.0.1:<hub_port>/#token=jd_...
// - HEAD requests never consume the nonce (guards against WebView/Lark link prefetching).
// - Expired or already-used nonces redirect safely to the bare hub URL (already signed-in
//   browsers enter seamlessly via localStorage; unauthenticated visitors hit normal Persona auth).
func (s *Server) handleOpenPersona(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	disc := persona.ProbeHub(r.Context(), cfg.PersonaHome, cfg.PersonaURL)
	fallbackHub := strings.TrimRight(disc.URL, "/")
	if fallbackHub == "" {
		fallbackHub = persona.DefaultHubURL
	}

	nonce := strings.TrimSpace(r.URL.Query().Get("nonce"))
	var ticket personaHandoffTicket
	valid := false
	if s.handoffs != nil {
		ticket, valid = s.handoffs.Consume(nonce)
	}
	if !valid {
		if disc.Online {
			http.Redirect(w, r, fallbackHub+"/", http.StatusFound)
			return
		}
		writeOpenPersonaFallbackHTML(w, http.StatusServiceUnavailable, fallbackHub,
			"当前未检测到运行中的本机 Persona 基座，请先启动 Persona 后再刷新重试。")
		return
	}

	targetHub := ticket.HubURL
	if targetHub == "" {
		targetHub = fallbackHub
	}
	if !disc.Online {
		writeOpenPersonaFallbackHTML(w, http.StatusServiceUnavailable, targetHub,
			"本机 Persona 基座当前未启动，请先启动 Persona 后重新从桌面管家打开。")
		return
	}

	autoURL, err := s.issuePersonaLoginURL(r.Context(), cfg.PersonaHome, targetHub, ticket.DeviceName)
	if err != nil {
		// Never expose master key or raw error secrets; fall back to clean Persona page so existing sessions work.
		http.Redirect(w, r, targetHub+"/", http.StatusFound)
		return
	}
	http.Redirect(w, r, autoURL, http.StatusFound)
}

func (s *Server) issuePersonaLoginURL(ctx context.Context, personaHome, hubURL, deviceName string) (string, error) {
	if s.issuePersonaWebURL != nil {
		return s.issuePersonaWebURL(ctx, hubURL, deviceName)
	}
	tok, err := persona.ResolveHubToken(personaHome)
	if err != nil {
		return "", err
	}
	cli, err := persona.NewClient(hubURL, tok)
	if err != nil {
		return "", err
	}
	issued, err := cli.IssueWebToken(ctx, deviceName)
	if err != nil {
		return "", err
	}
	return persona.BuildAutoLoginURL(hubURL, issued.Token)
}

func writeOpenPersonaFallbackHTML(w http.ResponseWriter, status int, hubURL, reason string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	safeHub := html.EscapeString(hubURL)
	safeReason := html.EscapeString(reason)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Persona Lark · 连接引导</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#f7f7f8;color:#1f2329;margin:0;padding:40px 20px}
.card{max-width:520px;margin:0 auto;background:#fff;border-radius:14px;padding:28px;box-shadow:0 4px 20px rgba(0,0,0,.06)}
h1{font-size:18px;margin:0 0 12px}p,li{font-size:14px;line-height:1.65;color:#4e5969}
code{background:#f2f3f5;padding:2px 6px;border-radius:5px;font-size:13px}
.btn{display:inline-block;margin-top:12px;padding:9px 16px;background:#1f2329;color:#fff;text-decoration:none;border-radius:8px;font-size:14px}
</style></head><body><div class="card">
<h1>未能自动进入 Persona 控制台</h1>
<p>%s</p>
<ol>
<li>确认本机 Persona 已启动（当前探测地址：<code>%s</code>）。</li>
<li>若打开后页面提示「粘贴登录链接或配对链接」，请在 Persona Lark 桌面管家点击「复制 Persona 专属登录链接」（或运行 <code>persona-lark persona-login --target copy</code>），<strong>切勿粘贴 <code>applink.larksuite.com</code> 链接</strong>。</li>
<li>若连接的是他人部署的远程 Persona，请在已登录设备打开「设置 › 设备 › 连接新设备 › 浏览器」拷贝登录链接。</li>
</ol>
<a class="btn" href="%s/">尝试直接打开 Persona</a>
</div></body></html>`, safeReason, safeHub, safeHub)
}
