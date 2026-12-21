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

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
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
	Paused      bool
	Pending     int
	Snoozed     int
	DebounceSec int
	Coalesced   int
	Samples     int
	AdoptionPct float64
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
		Disabled bool `json:"disabled"`
		Paused   bool `json:"paused"`
		Drafts   []struct {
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
		Paused:      resp.Paused,
		Pending:     pending,
		Snoozed:     snoozed,
		DebounceSec: resp.Learning.DebounceSec,
		Coalesced:   resp.Learning.CoalescedSaved,
		Samples:     resp.Learning.ExamplesCount,
		AdoptionPct: resp.Learning.AdoptionRatePct,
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
