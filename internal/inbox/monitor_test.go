package inbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

func fixture(t *testing.T) (*Monitor, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	t.Setenv("TEST_HOME", dir)
	const script = `#!/bin/sh
cd "$TEST_HOME" || exit 1
case "$*" in
 *"auth status"*) echo '{"identities":{"user":{"status":"ready","openId":"ou_owner"}}}' ;;
 *"+messages-search"*"--page-token page2"*) cat page ;;
 *"+messages-search"*) echo '{"ok":true,"identity":"user","data":{"has_more":true,"page_token":"page2","messages":[{"chat_type":"group","sender":{"id":"ou_other","sender_type":"user"},"message_id":"om_g","chat_id":"oc_group"}]}}' ;;
 *"+chat-messages-list"*"oc_chat"*) cat page ;;
 *"+messages-send"*"--as bot --user-id ou_owner"*) cat >card; echo '{"ok":true,"data":{"message_id":"om_card"}}' ;;
 *"+messages-reply"*"--as user --message-id om_in --text - --idempotency-key reply-"*) cat >>sent; test ! -e fail || exit 1; echo '{"ok":true,"identity":"user","data":{"message_id":"om_out"}}' ;;
 *"api GET /open-apis/im/v1/messages/om_"*)
 id=${5##*/}
 echo "{\"identity\":\"user\",\"data\":{\"items\":[{\"message_id\":\"$id\",\"chat_id\":\"oc_chat\",\"sender\":{\"id\":\"ou_other\",\"sender_type\":\"user\"},\"deleted\":false,\"create_time\":\"$TEST_STAMP\"}]}}";;
 *"im reactions list"*) echo "${TEST_LIST:-}" ;;
 *"im reactions create --as user"*'"emoji_type":"Get"'*)
 echo "$*" >>gets
 test ! -e fail || exit 1
 echo '{"identity":"user","data":{"operator":{"operator_id":"ou_owner"},"reaction_type":{"emoji_type":"Get"}}}' ;;
 *"api PATCH"*) echo '{"ok":true}' ;;
 *) exit 2;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	page := `{"ok":true,"identity":"user","data":{"messages":[{"chat_id":"oc_chat","chat_type":"p2p","message_id":"om_in","sender":{"name":"Alice","id":"ou_other","sender_type":"user"},"msg_type":"text","content":"明天什么时候开会？"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "page"), []byte(page), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(t.Context(), dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.lock.Close() })
	m.generate = func(context.Context, []lark.PrivateMessage) proposal {
		return proposal{Reply: "我核实一下。", Evidence: "测试依据"}
	}
	if err = m.scan(t.Context(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(m.data.Drafts) != 1 || m.data.Drafts["om_in"].Card != "om_card" {
		t.Fatal(m.data)
	}
	return m, dir
}

func TestDecision(t *testing.T) {
	m, dir := fixture(t)
	ctx := t.Context()
	if _, err := Open(ctx, dir, "test"); err == nil {
		t.Fatal("duplicate monitor")
	}
	key := m.data.Drafts["om_in"].Key
	ev := map[string]any{"operator_id": "ou_other", "type": "card.action.trigger", "action_tag": "button", "message_id": "om_card", "action_value": `{"inbox":"` + key + `","choice":"send","text":"fake"}`}
	m.card(ctx, ev)
	ev["operator_id"] = "ou_owner"
	ev["message_id"] = "om_other"
	m.card(ctx, ev)
	if _, err := os.Stat(filepath.Join(dir, "sent")); !os.IsNotExist(err) {
		t.Fatal("unauthorized send")
	}
	ev["message_id"] = "om_card"
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { m.card(ctx, ev) })
	}
	wg.Wait()
	m.lock.Close()
	again, err := Open(ctx, dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer again.lock.Close()
	again.card(ctx, ev)
	b, _ := os.ReadFile(filepath.Join(dir, "sent"))
	if string(b) != "我核实一下。" || again.data.Drafts["om_in"].Status != "已发送" {
		t.Fatal(string(b))
	}
}

func TestBlocked(t *testing.T) {
	for _, kind := range []string{"manual", "edit", "skip", "unknown", "expired", "new", "deleted"} {
		t.Run(kind, func(t *testing.T) {
			m, dir := fixture(t)
			d := m.data.Drafts["om_in"]
			choice := "send"
			path := filepath.Join(dir, "page")
			b, _ := os.ReadFile(path)
			s := string(b)
			switch kind {
			case "manual":
				s = strings.ReplaceAll(s, "ou_other", "ou_owner")
			case "edit":
				s = strings.ReplaceAll(s, "明天", "今天")
			case "skip":
				choice = "skip"
			case "unknown":
				os.WriteFile(filepath.Join(dir, "fail"), nil, 0600)
			case "expired":
				d.Created = time.Now().Add(-25 * time.Hour)
				m.data.Drafts[d.Source] = d
			case "new":
				s = strings.ReplaceAll(s, "om_in", "om_new")
			case "deleted":
				s = strings.ReplaceAll(s, `"content":`, `"deleted":true,"content":`)
			}
			if err := os.WriteFile(path, []byte(s), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Decide(t.Context(), d.Key, choice, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Decide(t.Context(), d.Key, "send", ""); err == nil {
				t.Fatal("repeated decision")
			}
			sent, _ := os.ReadFile(filepath.Join(dir, "sent"))
			if kind == "unknown" {
				if string(sent) != d.Reply || !strings.Contains(m.data.Drafts[d.Source].Status, "未知") {
					t.Fatal("bad unknown")
				}
			} else if len(sent) > 0 {
				t.Fatal("sent stale reply")
			}
		})
	}
}
