package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
)

const runtimeInfoFile = "studio-runtime.json"

type runtimeInfo struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

// WriteRuntimeInfo atomically records the live loopback Studio URL and token (0600)
// so the companion Bridge daemon can query /inbox and /todo without fighting over inbox.json.lock.
func WriteRuntimeInfo(studioHome, rawURL, token string) error {
	if strings.TrimSpace(studioHome) == "" || strings.TrimSpace(rawURL) == "" || strings.TrimSpace(token) == "" {
		return nil
	}
	if err := os.MkdirAll(studioHome, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(runtimeInfo{
		URL:   strings.TrimRight(strings.TrimSpace(rawURL), "/"),
		Token: strings.TrimSpace(token),
		PID:   os.Getpid(),
	})
	if err != nil {
		return err
	}
	target := filepath.Join(studioHome, runtimeInfoFile)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// RemoveRuntimeInfo cleans up the runtime discovery file on shutdown if it belongs to this PID.
func RemoveRuntimeInfo(studioHome string) {
	if strings.TrimSpace(studioHome) == "" {
		return
	}
	target := filepath.Join(studioHome, runtimeInfoFile)
	raw, err := os.ReadFile(target)
	if err != nil {
		return
	}
	var info runtimeInfo
	if json.Unmarshal(raw, &info) == nil && info.PID != 0 && info.PID != os.Getpid() {
		return
	}
	_ = os.Remove(target)
}

// LocalInboxView mirrors Bridge's InboxSnapshotView without creating a package cycle.
type LocalInboxView struct {
	Paused            bool
	Pending           int
	Snoozed           int
	DebounceSec       int
	Coalesced         int
	Samples           int
	AdoptionPct       float64
	GroupAtMe         bool
	GroupSkipAtAll    bool
	GroupFocusMode    bool
	GroupAckMode      string
	FocusChatsCount   int
	AutoReply         bool
	AutoReplyNotice   bool
	AlwaysReviewCount int
	VipWatchEnabled   bool
	VipWatchCount     int
	VipUrgentAfterMin int
	VipFoldedCount    int
}

// LocalRuntimeClient talks strictly to the local loopback Studio server using studio-runtime.json.
// Reading the file per request ensures Bridge automatically picks up Studio restarts and fresh session tokens.
type LocalRuntimeClient struct {
	studioHome string
	http       *http.Client
}

// NewLocalRuntimeClient creates a loopback-only client for cross-daemon Bridge -> Studio shortcuts.
func NewLocalRuntimeClient(studioHome string) *LocalRuntimeClient {
	return &LocalRuntimeClient{
		studioHome: studioHome,
		http: &http.Client{
			Transport: &http.Transport{Proxy: nil},
			Timeout:   8 * time.Second,
		},
	}
}

func (c *LocalRuntimeClient) load() (runtimeInfo, bool) {
	raw, err := os.ReadFile(filepath.Join(c.studioHome, runtimeInfoFile))
	if err != nil {
		return runtimeInfo{}, false
	}
	var info runtimeInfo
	if err := json.Unmarshal(raw, &info); err != nil || info.URL == "" || info.Token == "" {
		return runtimeInfo{}, false
	}
	u, err := url.Parse(info.URL)
	if err != nil || u.Scheme != "http" {
		return runtimeInfo{}, false
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return runtimeInfo{}, false
	}
	return info, true
}

func (c *LocalRuntimeClient) do(ctx context.Context, method, path string, body any, out any) (int, error) {
	info, ok := c.load()
	if !ok {
		return 0, errors.New("studio runtime unavailable")
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, info.URL+path, rdr)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Studio-Token", info.Token)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("studio HTTP %d", resp.StatusCode)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// InboxStatus fetches live private-inbox telemetry from the companion Studio process.
func (c *LocalRuntimeClient) InboxStatus(ctx context.Context) (LocalInboxView, bool) {
	var resp struct {
		Disabled            bool              `json:"disabled"`
		Paused              bool              `json:"paused"`
		GroupAtMe           bool              `json:"group_at_me"`
		GroupSkipAtAll      bool              `json:"group_skip_at_all"`
		GroupFocusMode      bool              `json:"group_focus_mode"`
		GroupAckMode        string            `json:"group_ack_mode"`
		FocusChats          map[string]string `json:"focus_chats"`
		AutoReply           bool              `json:"auto_reply"`
		AutoReplyNotice     bool              `json:"auto_reply_notice"`
		AlwaysReviewSenders map[string]string `json:"always_review_senders"`
		VipWatchEnabled     bool              `json:"vip_watch_enabled"`
		VipWatchSenders     map[string]string `json:"vip_watch_senders"`
		VipUrgentAfterMin   int               `json:"vip_urgent_after_min"`
		VipFoldedRecent     []any             `json:"vip_folded_recent"`
		Drafts              []struct {
			Status string `json:"status"`
		} `json:"drafts"`
		Learning struct {
			DebounceSec     int     `json:"debounce_sec"`
			CoalescedSaved  int     `json:"coalesced_saved"`
			ExamplesCount   int     `json:"examples_count"`
			AdoptionRatePct float64 `json:"adoption_rate_pct"`
		} `json:"learning"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/api/inbox", nil, &resp); err != nil || resp.Disabled {
		return LocalInboxView{}, false
	}
	pending, snoozed := 0, 0
	for _, d := range resp.Drafts {
		switch d.Status {
		case "pending", "redrafting", "investigating":
			pending++
		case "snoozed":
			snoozed++
		}
	}
	return LocalInboxView{
		Paused:            resp.Paused,
		Pending:           pending,
		Snoozed:           snoozed,
		DebounceSec:       resp.Learning.DebounceSec,
		Coalesced:         resp.Learning.CoalescedSaved,
		Samples:           resp.Learning.ExamplesCount,
		AdoptionPct:       resp.Learning.AdoptionRatePct,
		GroupAtMe:         resp.GroupAtMe,
		GroupSkipAtAll:    resp.GroupSkipAtAll,
		GroupFocusMode:    resp.GroupFocusMode,
		GroupAckMode:      resp.GroupAckMode,
		FocusChatsCount:   len(resp.FocusChats),
		AutoReply:         resp.AutoReply,
		AutoReplyNotice:   resp.AutoReplyNotice,
		AlwaysReviewCount: len(resp.AlwaysReviewSenders),
		VipWatchEnabled:   resp.VipWatchEnabled,
		VipWatchCount:     len(resp.VipWatchSenders),
		VipUrgentAfterMin: resp.VipUrgentAfterMin,
		VipFoldedCount:    len(resp.VipFoldedRecent),
	}, true
}

// SetInboxPause pauses or resumes private-inbox monitoring via the companion Studio process.
func (c *LocalRuntimeClient) SetInboxPause(ctx context.Context, paused bool) error {
	choice := "resume"
	if paused {
		choice = "pause"
	}
	_, err := c.do(ctx, http.MethodPost, "/api/inbox", map[string]string{"choice": choice}, nil)
	return err
}

// SetInboxGroup toggles group @me drafting via the companion Studio process.
func (c *LocalRuntimeClient) SetInboxGroup(ctx context.Context, enabled bool) error {
	choice := "group_at_me_off"
	if enabled {
		choice = "group_at_me_on"
	}
	_, err := c.do(ctx, http.MethodPost, "/api/inbox", map[string]string{"choice": choice}, nil)
	return err
}

// SetInboxAuto toggles smart P2P auto-reply via the companion Studio process.
func (c *LocalRuntimeClient) SetInboxAuto(ctx context.Context, enabled bool) error {
	choice := "auto_reply_off"
	if enabled {
		choice = "auto_reply_on"
	}
	_, err := c.do(ctx, http.MethodPost, "/api/inbox", map[string]string{"choice": choice}, nil)
	return err
}

// SetInboxGroupAckMode updates group @me pure-acknowledgement mode via the companion Studio process.
func (c *LocalRuntimeClient) SetInboxGroupAckMode(ctx context.Context, mode string) error {
	_, err := c.do(ctx, http.MethodPost, "/api/inbox/prefs", map[string]string{"action": "group_ack_mode", "mode": mode}, nil)
	return err
}

// SetInboxVip toggles full-group VIP/boss feedback radar via the companion Studio process.
func (c *LocalRuntimeClient) SetInboxVip(ctx context.Context, enabled bool) error {
	choice := "vip_watch_off"
	if enabled {
		choice = "vip_watch_on"
	}
	_, err := c.do(ctx, http.MethodPost, "/api/inbox", map[string]string{"choice": choice}, nil)
	return err
}

// ListTodos fetches unified Lark + local todos from the companion Studio process.
func (c *LocalRuntimeClient) ListTodos(ctx context.Context) ([]cards.TodoCardItem, string, bool) {
	var resp struct {
		Disabled bool   `json:"disabled"`
		Note     string `json:"note"`
		Items    []struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
			Source  string `json:"source"`
			Due     string `json:"due"`
		} `json:"items"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/api/todos", nil, &resp); err != nil || resp.Disabled {
		return nil, "", false
	}
	out := make([]cards.TodoCardItem, 0, len(resp.Items))
	for _, it := range resp.Items {
		out = append(out, cards.TodoCardItem{ID: it.ID, Summary: it.Summary, Source: it.Source, Due: it.Due})
	}
	return out, resp.Note, true
}

// CompleteTodo marks a todo completed via the companion Studio process.
func (c *LocalRuntimeClient) CompleteTodo(ctx context.Context, id, source string) (bool, error) {
	if _, ok := c.load(); !ok {
		return false, nil
	}
	_, err := c.do(ctx, http.MethodPost, "/api/todos", map[string]string{
		"action": "complete",
		"id":     id,
		"source": source,
	}, nil)
	return true, err
}

// CreatePersonaHandoff asks the running local Studio daemon to issue a short-lived single-use
// loopback handoff URL and corresponding safe Lark AppLink (carrying zero Persona credentials).
// Returns (resp, running, err); running=false when no local Studio daemon is active.
func (c *LocalRuntimeClient) CreatePersonaHandoff(ctx context.Context, target, deviceName, domain string) (*PersonaHandoffResponse, bool, error) {
	if _, ok := c.load(); !ok {
		return nil, false, nil
	}
	var resp PersonaHandoffResponse
	status, err := c.do(ctx, http.MethodPost, "/api/persona/handoff", map[string]string{
		"target":      strings.TrimSpace(target),
		"device_name": strings.TrimSpace(deviceName),
		"domain":      strings.TrimSpace(domain),
	}, &resp)
	if err != nil {
		// Connection refused / dead stale runtime file -> treat Studio as not running so caller can fall back.
		if status == 0 {
			return nil, false, nil
		}
		return &resp, true, err
	}
	if !resp.OK || strings.TrimSpace(resp.AppLink) == "" {
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = "本地后台未返回有效跳转链接"
		}
		return &resp, true, errors.New(msg)
	}
	return &resp, true, nil
}
