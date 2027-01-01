// Author: xiaolicheng
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/bridge"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// Exercise the actual CLI adapter, callback parser, monitor and HTTP client.
// Only the remote Hub and the lark-cli executable are replaced.
func TestApprovalCallbackRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	bin := filepath.Join(dir, "lark-cli")
	const script = `#!/bin/sh
set -eu
case "$1 $2" in
  "im +messages-send") test "$6" = oc_owner; cat > "$HOME/card" ;;
  "api PATCH") test "$3" = /open-apis/im/v1/messages/om_card; printf '%s' "$7" > "$HOME/patch" ;;
  *) exit 1 ;;
esac
echo '{"ok":true,"data":{"message_id":"om_card"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var posts atomic.Int32
	const task = `{"id":"t","phase":"NEEDS_YOU","supervisor":"s","ask":{"id":"q","round":3,"options":[{"label":"Start","value":"go"},{"label":"Stop","value":"stop"}]}}`
	// Keep plaintext loopback port probes out of the strict route assertions.
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/tasks":
			fmt.Fprint(w, `{"tasks":[`+task+`],"next_cursor":null}`)
		case "GET /api/v1/tasks/t":
			fmt.Fprint(w, `{"task":`+task+`}`)
		case "GET /api/v1/sessions":
			fmt.Fprint(w, `{"sessions":[{"id":"s","machine_id":"m"}]}`)
		case "GET /api/v1/interactions":
			fmt.Fprint(w, `{"interactions":[]}`)
		case "GET /api/v1/task-plans":
			fmt.Fprint(w, `{"plans":[]}`)
		case "POST /api/v1/sessions/m/s/messages":
			posts.Add(1)
			var msg map[string]string
			if json.NewDecoder(r.Body).Decode(&msg) != nil || !strings.HasPrefix(msg["client_msg_id"], "lark-taskask-") || !strings.Contains(msg["text"], "选择了：go。") {
				t.Error("incorrect supervisor write", msg)
			}
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Error("unexpected route", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()
	c, err := persona.NewClient(hub.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	c.HTTP.Transport = hub.Client().Transport
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dir)
	cfg.OwnerOpenID, cfg.OwnerChatID = "ou_owner", "oc_owner"
	bot := lark.NewCLIClient(bin, "")
	e := bridge.NewEngine(cfg, st, c, bot, bot)
	if e.RunMonitorTick(t.Context(), time.Now()) != 1 {
		t.Fatal("no decision card")
	}
	read := func(name string, v any) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, v); err != nil {
			t.Fatal(err)
		}
	}
	var card struct {
		Body struct {
			Elements []struct {
				Behaviors []struct{ Value json.RawMessage }
			}
		}
	}
	read("card", &card)
	var actions []string
	for _, el := range card.Body.Elements {
		for _, b := range el.Behaviors {
			actions = append(actions, string(b.Value))
		}
	}
	if len(actions) != 2 {
		t.Fatal(actions)
	}
	click := func(actor, id string, idx int) error {
		t.Helper()
		a, ok := parseCardAction(map[string]any{"type": "card.action.trigger", "event_id": id, "operator_id": actor, "message_id": "om_card", "chat_id": "oc_owner", "action_value": actions[idx]})
		if !ok || a.QuestionID != "taskask:t@q#3" {
			t.Fatal("bad callback", a)
		}
		return e.HandleCardAction(t.Context(), a)
	}
	if click("ou_other", "ev0", 0) == nil || posts.Load() != 0 {
		t.Fatal("unauthorized request")
	}
	if click("ou_owner", "ev1", 0) == nil || posts.Load() != 1 {
		t.Fatal("lost initial request or false success")
	}
	var patch struct{ Content string }
	read("patch", &patch)
	if !strings.Contains(patch.Content, "回执尚未核实") || strings.Contains(patch.Content, `"kind":"answer"`) {
		t.Fatal(patch.Content)
	}
	if click("ou_owner", "ev1", 0) != nil || click("ou_owner", "ev2", 1) == nil || posts.Load() != 1 {
		t.Fatal("duplicate or conflicting request", posts.Load())
	}
}
