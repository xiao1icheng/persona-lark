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

// Exercise the actual CLI wire format and both callback envelopes. No real
// accounts, installed Lark binary or upstream sessions are used.
func TestTaskAskWireRework(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("WIRE", dir)
	bin := filepath.Join(dir, "fake-lark")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
case "$*" in
 *"+messages-send"*"--chat-id oc_dm"*) cat > "$WIRE/sent" ;;
 *"PATCH /open-apis/im/v1/messages/om_task"*) for arg do :; done; printf '%s' "$arg" > "$WIRE/patched" ;;
 *) exit 2 ;;
esac
echo '{"ok":true,"data":{"message_id":"om_task"}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	const task = `{"id":"t","phase":"needs_you","supervisor":"sup","ask":{"id":"a","round":1,"question":"%s","options":[{"value":"grant","label":"解锁","grants_execute":true},{"value":"quartz-40361"}]}}`
	var changed, working atomic.Bool
	var posts, requests atomic.Int32
	// Keep plaintext loopback port probes out of the strict route assertions.
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method == "POST" {
			posts.Add(1)
		}
		question := "原题"
		if changed.Load() {
			question = "新题"
		}
		body := fmt.Sprintf(task, question)
		if working.Load() {
			body = `{"id":"t","phase":"working"}`
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/tasks":
			fmt.Fprintf(w, `{"tasks":[%s]}`, body)
		case "GET /api/v1/tasks/t":
			fmt.Fprintf(w, `{"task":%s}`, body)
		case "GET /api/v1/task-plans":
			fmt.Fprint(w, `{"plans":[]}`)
		case "GET /api/v1/interactions":
			fmt.Fprint(w, `{"interactions":[]}`)
		case "GET /api/v1/sessions":
			fmt.Fprint(w, `{"sessions":[{"id":"sup","machine_id":"m"}]}`)
		case "POST /api/v1/sessions/m/sup/messages":
			var msg map[string]string
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				t.Error(err)
			}
			if posts.Load() == 1 {
				if !strings.Contains(msg["text"], "quartz-40361") {
					t.Error("incorrect option")
				}
				w.WriteHeader(422)
			} else {
				if !strings.HasPrefix(msg["client_msg_id"], "lark-taskask-reassign-") || !strings.Contains(msg["text"], "不授予执行权") {
					t.Error("invalid reassign")
				}
				w.WriteHeader(202)
				fmt.Fprint(w, `{"ok":true,"status":"accepted"}`)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()
	cfg := config.Default(dir)
	cfg.OwnerOpenID, cfg.OwnerChatID, cfg.PersonaURL = "ou_owner", "oc_dm", hub.URL
	client, err := persona.NewClient(hub.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = hub.Client().Transport
	bot := lark.NewCLIClient(bin, "test")
	ctx := t.Context()
	newEngine := func() *bridge.Engine {
		st, err := store.Open(filepath.Join(dir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		return bridge.NewEngine(cfg, st, client, bot, nil)
	}
	engine := newEngine()
	tick := func() { engine.RunMonitorTick(ctx, time.Now()) }
	wire := func(file string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if file == "patched" {
			var outer struct{ Content string }
			if err = json.Unmarshal(b, &outer); err != nil {
				t.Fatal(err)
			}
			b = []byte(outer.Content)
		}
		if len(b) > 28000 || strings.Contains(string(b), "quartz-40361") {
			t.Fatal("unsafe wire")
		}
		return string(b)
	}
	action := func(raw, kind string) bridge.CardAction {
		t.Helper()
		var card struct {
			Body struct {
				Elements []struct {
					Behaviors []struct{ Value map[string]any }
				}
			}
		}
		if err := json.Unmarshal([]byte(raw), &card); err != nil {
			t.Fatal(err)
		}
		for _, el := range card.Body.Elements {
			for _, b := range el.Behaviors {
				if b.Value["kind"] != kind {
					continue
				}
				ev := map[string]any{"operator": map[string]any{"open_id": "ou_owner"}, "context": map[string]any{"open_message_id": "om_task", "open_chat_id": "oc_dm"}, "action": map[string]any{"value": b.Value}}
				if kind == "taskask_reassign" {
					v, _ := json.Marshal(b.Value)
					ev = map[string]any{"type": "card.action.trigger", "operator_id": "ou_owner", "message_id": "om_task", "chat_id": "oc_dm", "action_value": string(v)}
				}
				a, ok := parseCardAction(ev)
				if !ok || a.Version == "" {
					t.Fatal(a)
				}
				return a
			}
		}
		t.Fatalf("missing %s", kind)
		return bridge.CardAction{}
	}
	tick()
	old := action(wire("sent"), "answer")
	changed.Store(true)
	before := requests.Load()
	if engine.HandleCardAction(ctx, old) == nil || posts.Load() != 0 || requests.Load() == before {
		t.Fatal("stale version")
	}
	raw := wire("patched")
	next := action(raw, "answer")
	if old.Version == next.Version || strings.Contains(raw, "原题") || !strings.Contains(raw, "新题") {
		t.Fatal("mixed snapshots")
	}
	if engine.HandleCardAction(ctx, next) == nil || posts.Load() != 1 {
		t.Fatal("422 not seen")
	}
	reassign := action(wire("patched"), "taskask_reassign")
	if reassign.Version != next.Version {
		t.Fatal("retry version")
	}
	if engine.HandleCardAction(ctx, reassign) == nil || posts.Load() != 2 || !strings.Contains(wire("patched"), "尚未核实") {
		t.Fatal("accepted without delivery proof reported as delivered")
	}
	engine = newEngine()
	if engine.HandleCardAction(ctx, next) == nil || posts.Load() != 2 {
		t.Fatal("duplicate after restart")
	}
	working.Store(true)
	tick()
	if last := wire("patched"); !strings.Contains(last, `"template":"grey"`) || !strings.Contains(last, "改派结果请以督办回复为准") || strings.Contains(last, "green") {
		t.Fatal(last)
	}
}
