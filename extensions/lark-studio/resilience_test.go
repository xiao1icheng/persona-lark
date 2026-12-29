// Author: xiaolicheng
package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

func hasViewText(v *wire.View, sub string) bool {
	if v == nil {
		return false
	}
	for _, sec := range v.Sections {
		if strings.Contains(sec.Title, sub) {
			return true
		}
		for _, it := range sec.Items {
			if strings.Contains(it.Title, sub) || strings.Contains(it.Subtitle, sub) {
				return true
			}
		}
	}
	return false
}

func TestTimeoutRendersBusyRetryInsteadOfOfflineRestart(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	const tok = "tok-timeout-check"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()

	a := &app{
		name:        "飞书协同",
		studioHome:  t.TempDir(),
		studioURL:   ts.URL,
		studioToken: tok,
	}

	views := []struct {
		name      string
		refreshID string
		fn        func(context.Context, *ext.UIRequest) (*wire.View, error)
	}{
		{"task-queue", "q_refresh", a.taskQueueView},
		{"account-pool", "refresh", a.accountPoolView},
		{"vip-radar", "refresh", a.vipRadarView},
	}

	for _, tc := range views {
		tctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		v, err := tc.fn(tctx, newTestUIReq(6, "", "", nil))
		cancel()
		if err != nil {
			t.Fatalf("%s render returned unexpected err: %v", tc.name, err)
		}
		if hasButtonAction(v, "start_studio") {
			t.Fatalf("%s timeout view MUST NOT show start_studio kill/restart button", tc.name)
		}
		if !hasButtonAction(v, tc.refreshID) {
			t.Fatalf("%s timeout view must show %s retry button", tc.name, tc.refreshID)
		}
		if !hasViewText(v, "响应超时") {
			t.Fatalf("%s timeout view expected timeout explanation, got sections: %+v", tc.name, v.Sections)
		}
	}
}

func TestIsStudioOnlineProbesLightweightConfigEvenWhenOverviewHangs(t *testing.T) {
	overviewRelease := make(chan struct{})
	defer close(overviewRelease)

	const tok = "tok-online-probe"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/config":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"config":{}}`))
		case "/api/overview":
			select {
			case <-overviewRelease:
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	a := &app{name: "飞书协同", studioHome: t.TempDir(), studioURL: ts.URL, studioToken: tok}
	start := time.Now()
	online := a.isStudioOnline(context.Background())
	elapsed := time.Since(start)
	if !online {
		t.Fatal("expected isStudioOnline=true via /api/config even while /api/overview hangs")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected lightweight /api/config probe <500ms, got %v", elapsed)
	}
}

func TestVipRadarRendersInitializingStateGracefully(t *testing.T) {
	const tok = "tok-inbox-init"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"disabled":false,"initializing":true,"warning":"个人飞书消息监控正在后台初始化，请稍候点击刷新","drafts":[]}`))
	}))
	defer ts.Close()

	a := &app{name: "飞书协同", studioHome: t.TempDir(), studioURL: ts.URL, studioToken: tok}
	v, err := a.vipRadarView(context.Background(), newTestUIReq(6, "", "", nil))
	if err != nil {
		t.Fatalf("vipRadarView failed: %v", err)
	}
	if !hasViewText(v, "正在后台初始化") || hasViewText(v, "尚未开启") {
		t.Fatalf("expected initializing state rather than disabled, got: %+v", v.Sections)
	}
	if !hasButtonAction(v, "refresh") {
		t.Fatalf("expected refresh button during inbox initialization")
	}
}
