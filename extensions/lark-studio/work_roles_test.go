// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

func TestWorkRolesTabAndDynamicQueueDropdown(t *testing.T) {
	var mu sync.Mutex
	roles := []studioWorkRole{
		{ID: "dev1", DisplayName: "技术 1 (Gemini)", Group: "dev", Provider: "agy", Model: "gemini-pro-high", Worktree: true, Enabled: true, InPersona: true},
		{ID: "review1", DisplayName: "对抗审核 1", Group: "review", Provider: "agy", ReadOnly: true, Enabled: true, InPersona: true},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != "tok-wr-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/api/account-pool":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pools": map[string]any{"total": 1, "healthy": 1, "providers": map[string]any{}}})
		case "/api/account-pool/oauth":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/work-roles":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				switch body["action"] {
				case "scale":
					roles = append(roles, studioWorkRole{ID: "dev2", DisplayName: "技术 2 (Codex)", Group: "dev", Provider: "codex", Worktree: true, Enabled: true})
				case "template":
					tplID, _ := body["template"].(string)
					roles = append(roles, studioWorkRole{ID: tplID, DisplayName: "@" + tplID, Group: "custom", Provider: "agy", ReadOnly: tplID == "oncall", Enabled: true})
				case "upsert":
					raw, _ := json.Marshal(body["role"])
					var nr studioWorkRole
					_ = json.Unmarshal(raw, &nr)
					updated := false
					for i := range roles {
						if roles[i].ID == nr.ID {
							roles[i] = nr
							updated = true
						}
					}
					if !updated {
						roles = append(roles, nr)
					}
				case "delete":
					id, _ := body["id"].(string)
					var kept []studioWorkRole
					for _, x := range roles {
						if x.ID != id {
							kept = append(kept, x)
						}
					}
					roles = kept
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "操作完成", "roles": roles, "enabled_count": len(roles), "total_count": len(roles), "max_concurrent": 3, "persona_online": true})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "roles": roles, "enabled_count": len(roles), "total_count": len(roles), "max_concurrent": 3, "persona_online": true})
		case "/api/queue":
			avail := []map[string]any{{"id": "main", "label": "main · 主脑编排"}}
			for _, x := range roles {
				avail = append(avail, map[string]any{"id": x.ID, "label": "@" + x.ID + " · " + x.DisplayName})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":              true,
				"control":         map[string]any{"max_concurrent": 3, "max_queue_size": 0},
				"available_roles": avail,
			})
		}
	}))
	defer srv.Close()

	a := &app{name: "飞书协同", studioURL: srv.URL, studioToken: "tok-wr-1"}
	ctx := context.Background()

	// 1. Switch to Work Roles page tab and validate wire.CheckView
	req := &ext.UIRequest{}
	req.UIVersion = 8
	req.State = ext.EncodeState(accountPoolState{PageTab: "roles"})
	v, err := a.accountPoolView(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.CheckView(v); err != nil {
		t.Fatalf("work roles view failed wire.CheckView: %v", err)
	}

	// 2. Scale +1 dev role via action
	req.Action = "wr_scale:dev"
	res, err := a.accountPoolAction(ctx, req)
	if err != nil || res == nil || res.View == nil {
		t.Fatalf("wr_scale:dev failed: res=%+v err=%v", res, err)
	}
	if err := wire.CheckView(res.View); err != nil {
		t.Fatalf("post-scale view failed wire.CheckView: %v", err)
	}

	// 2b. Add @office & @oncall specialty templates via action and verify wire.CheckView
	for _, tpl := range []string{"office", "oncall"} {
		req.Action = "wr_tpl:" + tpl
		tplRes, tplErr := a.accountPoolAction(ctx, req)
		if tplErr != nil || tplRes == nil || tplRes.View == nil {
			t.Fatalf("wr_tpl:%s failed: res=%+v err=%v", tpl, tplRes, tplErr)
		}
		if err := wire.CheckView(tplRes.View); err != nil {
			t.Fatalf("post-template(%s) view failed wire.CheckView: %v", tpl, err)
		}
	}

	// 3. Create custom role @sec and open detail view
	req.Action = "wr_create"
	req.Values = map[string]string{
		"wr_id":       "sec",
		"wr_name":     "安全审计",
		"wr_group":    "custom",
		"wr_provider": "claude",
		"wr_readonly": "true",
		"wr_worktree": "false",
	}
	res, err = a.accountPoolAction(ctx, req)
	if err != nil || res == nil || res.View == nil {
		t.Fatalf("wr_create failed: res=%+v err=%v", res, err)
	}

	detailReq := &ext.UIRequest{}
	detailReq.UIVersion = 8
	detailReq.State = ext.EncodeState(accountPoolState{PageTab: "roles", OpenRole: "sec"})
	dv, err := a.accountPoolView(ctx, detailReq)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.CheckView(dv); err != nil {
		t.Fatalf("work role detail view failed wire.CheckView: %v", err)
	}

	// 4. Task Queue view dynamically includes custom role @sec in its dropdown choices
	qReq := &ext.UIRequest{}
	qReq.UIVersion = 8
	qv, err := a.taskQueueView(ctx, qReq)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.CheckView(qv); err != nil {
		t.Fatalf("task queue view with dynamic roles failed wire.CheckView: %v", err)
	}
	rawQ, _ := json.Marshal(qv)
	if !containsSubstr(string(rawQ), `"value":"sec"`) {
		t.Fatalf("expected custom role sec in task queue choices, got %s", string(rawQ))
	}
}

func containsSubstr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexStr(s, sub) >= 0)
}

func indexStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
