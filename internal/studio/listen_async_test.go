// Author: xiaolicheng
package studio

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/inbox"
)

func TestListenAndServeDoesNotBlockOnSlowInboxInit(t *testing.T) {
	t.Setenv("STUDIO_INBOX_PROFILE", "cli_slow_init_profile")
	srv, _ := newQueueTestStudio(t)

	releaseOpen := make(chan struct{})
	openStarted := make(chan struct{})
	var openOnce sync.Once
	srv.inboxOpenFn = func(ctx context.Context, home, profile string) (*inbox.Monitor, error) {
		openOnce.Do(func() { close(openStarted) })
		select {
		case <-releaseOpen:
			return nil, errors.New("私聊账号或状态异常，停止处理")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	addr, err := srv.ListenAndServe(ctx, 0)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ListenAndServe failed: %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("ListenAndServe blocked on inbox.Open (elapsed=%v), expected immediate readiness", elapsed)
	}

	// Verify studio-runtime.json was written immediately and points to the live loopback address.
	rtRaw, err := os.ReadFile(filepath.Join(srv.cfg.StudioHome, runtimeInfoFile))
	if err != nil {
		t.Fatalf("expected studio-runtime.json written immediately, err=%v", err)
	}
	var rt struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rtRaw, &rt); err != nil || rt.URL != "http://"+addr || rt.Token != srv.SessionToken() {
		t.Fatalf("unexpected studio-runtime.json: %s", string(rtRaw))
	}

	// Ensure async inbox.Open is running and blocked while HTTP API is already responsive.
	select {
	case <-openStarted:
	case <-time.After(time.Second):
		t.Fatal("expected async inboxOpenFn to be invoked")
	}

	client := &http.Client{Timeout: 2 * time.Second}
	doGET := func(path string) (int, map[string]any) {
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Studio-Token", srv.SessionToken())
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// /api/config and /api/queue must succeed immediately while inbox.Open is still blocked.
	if code, body := doGET("/api/config"); code != http.StatusOK || body["ok"] != true {
		t.Fatalf("expected /api/config 200 ok=true, got %d %+v", code, body)
	}
	if code, body := doGET("/api/queue"); code != http.StatusOK || body["ok"] != true {
		t.Fatalf("expected /api/queue 200 ok=true, got %d %+v", code, body)
	}

	// /api/inbox must report initializing=true (NOT disabled=true) while inbox.Open is in flight.
	code, inbBody := doGET("/api/inbox")
	if code != http.StatusOK || inbBody["initializing"] != true || inbBody["disabled"] != false {
		t.Fatalf("expected /api/inbox initializing=true disabled=false during async init, got %d %+v", code, inbBody)
	}

	// Concurrent reads while inbox init finishes with a fatal lock error must remain race-free and surface warning.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = doGET("/api/inbox")
			_, _ = doGET("/api/todos")
		}()
	}
	close(releaseOpen)
	wg.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, body := doGET("/api/inbox")
		if body["disabled"] == true {
			warn, _ := body["warning"].(string)
			if !strings.Contains(warn, "初始化失败") {
				t.Fatalf("expected failure warning after inbox init error, got %+v", body)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected /api/inbox to settle into disabled=true with warning after fatal init error")
}
