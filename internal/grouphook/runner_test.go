// Author: xiaolicheng
package grouphook

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type fakeMessenger struct {
	mu           sync.Mutex
	replies      []string
	sends        []string
	reactions    []string
	failReplyErr error
}

func (f *fakeMessenger) ReplyMarkdown(_ context.Context, messageID, markdown string, _ bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failReplyErr != nil {
		return "", f.failReplyErr
	}
	f.replies = append(f.replies, messageID+"|"+markdown)
	return "om_reply_1", nil
}

func (f *fakeMessenger) SendMarkdown(_ context.Context, chatID, markdown string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, chatID+"|"+markdown)
	return "om_send_1", nil
}

func (f *fakeMessenger) AddReaction(_ context.Context, messageID, emoji string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reactions = append(f.reactions, messageID+"|"+emoji)
	return nil
}

func baseHook(t *testing.T) config.GroupCommandHookConfig {
	t.Helper()
	return config.GroupCommandHookConfig{
		ID:             "pack-hook",
		Enabled:        true,
		BotProfile:     "helper-bot",
		BotOpenID:      "ou_bot_helper_01",
		AllowedChatIDs: []string{"oc_group_allow_01"},
		Command:        filepath.Join(t.TempDir(), "pack.py"),
		TimeoutS:       30,
		MaxConcurrent:  2,
		BusyReply:      "busy now",
		ReactionEmoji:  "OK",
		NotifyOwner:    true,
		SkipOlderThanS: 600,
	}
}

func flatGroupEvent(msgID, chatID, senderType, text string, mentions []any, createdAt time.Time) map[string]any {
	return map[string]any{
		"type":         "im.message.receive_v1",
		"event_id":     "ev_" + msgID,
		"message_id":   msgID,
		"chat_id":      chatID,
		"chat_type":    "group",
		"message_type": "text",
		"sender_id":    "ou_human_01",
		"sender_type":  senderType,
		"content":      text,
		"mentions":     mentions,
		"create_time":  strconv.FormatInt(createdAt.UnixMilli(), 10),
	}
}

func TestParseGroupEvent_BothFormatsAndHardGates(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	// 1. Flat lark-cli NDJSON passes for human group message.
	ev, ok := ParseGroupEvent(flatGroupEvent("om_1", "oc_group_allow_01", "user", "@Bot build test", []any{
		map[string]any{"id": "ou_bot_helper_01", "key": "@_user_1", "name": "Bot"},
	}, now))
	if !ok || ev.MessageID != "om_1" || ev.ChatID != "oc_group_allow_01" || len(ev.Mentions) != 1 || ev.Mentions[0].ID != "ou_bot_helper_01" {
		t.Fatalf("unexpected parsed flat event: ok=%v ev=%+v", ok, ev)
	}

	// 2. Nested Lark V2 webhook envelope passes for human group message.
	nested := map[string]any{
		"header": map[string]any{"event_id": "ev_nested", "create_time": strconv.FormatInt(now.UnixMilli(), 10)},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_type": "user",
				"sender_id":   map[string]any{"open_id": "ou_human_02"},
			},
			"message": map[string]any{
				"message_id":   "om_nested_1",
				"chat_id":      "oc_group_allow_01",
				"chat_type":    "group",
				"message_type": "text",
				"content":      `{"text":"@_user_1 build test"}`,
				"create_time":  strconv.FormatInt(now.UnixMilli(), 10),
				"mentions": []any{
					map[string]any{"key": "@_user_1", "name": "Bot", "id": map[string]any{"open_id": "ou_bot_helper_01"}},
				},
			},
		},
	}
	nev, ok := ParseGroupEvent(nested)
	if !ok || nev.MessageID != "om_nested_1" || nev.SenderOpenID != "ou_human_02" || len(nev.Mentions) != 1 || nev.Mentions[0].ID != "ou_bot_helper_01" {
		t.Fatalf("unexpected nested event: ok=%v ev=%+v", ok, nev)
	}

	// 3. Rejects non-group (p2p), bot/app/empty sender_type.
	p2p := flatGroupEvent("om_2", "oc_dm_1", "user", "hi", nil, now)
	p2p["chat_type"] = "p2p"
	if _, ok := ParseGroupEvent(p2p); ok {
		t.Fatalf("expected p2p event rejected")
	}
	for _, st := range []string{"bot", "app", "", "unknown"} {
		bad := flatGroupEvent("om_3", "oc_group_allow_01", st, "build test", nil, now)
		if _, ok := ParseGroupEvent(bad); ok {
			t.Fatalf("expected sender_type=%q rejected", st)
		}
	}
}

func TestManager_SecurityGatesDedupAndRouting(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	bot := &fakeMessenger{}
	var notices []string
	var payloads []Payload

	execFn := func(_ context.Context, _ config.GroupCommandHookConfig, stdinJSON []byte) ([]byte, []byte, error) {
		var p Payload
		if err := json.Unmarshal(stdinJSON, &p); err != nil {
			return nil, nil, err
		}
		payloads = append(payloads, p)
		return []byte(`{"status":"blocked_prod","group_reply_sent":false,"group_reply_markdown":"prod blocked","owner_notice_title":"Prod Requested","owner_notice_level":"orange","owner_notice_body":"please confirm prod version"}`), nil, nil
	}

	mgr := NewManager([]config.GroupCommandHookConfig{baseHook(t)}, Deps{
		Store:        st,
		MessengerFor: func(string) Messenger { return bot },
		NotifyOwner: func(_ context.Context, hookID, title, level, body, idem string) {
			notices = append(notices, hookID+"|"+title+"|"+level+"|"+body+"|"+idem)
		},
		Exec: execFn,
		Now:  func() time.Time { return now },
		Log:  func(string, ...any) {},
	})

	mentionBot := []any{map[string]any{"id": "ou_bot_helper_01", "key": "@_user_1", "name": "Bot"}}
	mentionOther := []any{map[string]any{"id": "ou_other_bot", "key": "@_user_1", "name": "Other"}}
	mentionAll := []any{map[string]any{"id": "all", "key": "@_all", "name": "All"}}

	// Wrong bot profile -> 0
	if n := mgr.HandleEventSync(context.Background(), "other-profile", flatGroupEvent("om_a", "oc_group_allow_01", "user", "build test", mentionBot, now)); n != 0 {
		t.Fatalf("expected 0 for wrong profile, got %d", n)
	}
	// Unallowlisted group -> 0
	if n := mgr.HandleEventSync(context.Background(), "helper-bot", flatGroupEvent("om_b", "oc_unlisted_99", "user", "build test", mentionBot, now)); n != 0 {
		t.Fatalf("expected 0 for unlisted chat, got %d", n)
	}
	// Mentioned another bot -> 0
	if n := mgr.HandleEventSync(context.Background(), "helper-bot", flatGroupEvent("om_c", "oc_group_allow_01", "user", "build test", mentionOther, now)); n != 0 {
		t.Fatalf("expected 0 for other bot mention, got %d", n)
	}
	// Bare @all without bot open_id -> 0
	if n := mgr.HandleEventSync(context.Background(), "helper-bot", flatGroupEvent("om_d", "oc_group_allow_01", "user", "@all build test", mentionAll, now)); n != 0 {
		t.Fatalf("expected 0 for @all without bot mention, got %d", n)
	}
	// Stale replayed message -> 0
	if n := mgr.HandleEventSync(context.Background(), "helper-bot", flatGroupEvent("om_e", "oc_group_allow_01", "user", "build test", mentionBot, now.Add(-20*time.Minute))); n != 0 {
		t.Fatalf("expected 0 for stale message, got %d", n)
	}
	if len(payloads) != 0 {
		t.Fatalf("no gated event should execute hook, got %d", len(payloads))
	}

	// Valid event -> dispatched once, reaction sent, fallback markdown reply sent, owner notified.
	ev := flatGroupEvent("om_valid_1", "oc_group_allow_01", "user", "@Bot 打 prod 包", mentionBot, now.Add(-5*time.Second))
	if n := mgr.HandleEventSync(context.Background(), "helper-bot", ev); n != 1 {
		t.Fatalf("expected 1 dispatch, got %d", n)
	}
	if len(payloads) != 1 || payloads[0].MessageID != "om_valid_1" {
		t.Fatalf("unexpected payloads: %+v", payloads)
	}
	if len(bot.reactions) != 1 || bot.reactions[0] != "om_valid_1|OK" {
		t.Fatalf("expected reaction receipt, got %v", bot.reactions)
	}
	if len(bot.replies) != 1 || bot.replies[0] != "om_valid_1|prod blocked" {
		t.Fatalf("expected group reply markdown, got %v", bot.replies)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "orange|please confirm prod version") {
		t.Fatalf("expected owner notice, got %v", notices)
	}

	// Same message replayed in same manager -> deduped.
	if n := mgr.HandleEventSync(context.Background(), "helper-bot", ev); n != 0 {
		t.Fatalf("expected duplicate replay ignored, got %d", n)
	}

	// Brand new manager on same store (simulates process restart) -> still deduped persistently.
	mgr2 := NewManager([]config.GroupCommandHookConfig{baseHook(t)}, Deps{
		Store:        st,
		MessengerFor: func(string) Messenger { return bot },
		Exec:         execFn,
		Now:          func() time.Time { return now },
		Log:          func(string, ...any) {},
	})
	if n := mgr2.HandleEventSync(context.Background(), "helper-bot", ev); n != 0 {
		t.Fatalf("expected persisted dedup across restart, got %d", n)
	}
}

func TestManager_ConcurrencyBusyReplyAndErrorFallback(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	hook := baseHook(t)
	hook.MaxConcurrent = 1
	hook.BusyReply = "打包中，请稍候"

	bot := &fakeMessenger{failReplyErr: errors.New("reply failed")}
	started := make(chan struct{})
	release := make(chan struct{})
	var notices []string

	mgr := NewManager([]config.GroupCommandHookConfig{hook}, Deps{
		MessengerFor: func(string) Messenger { return bot },
		NotifyOwner: func(_ context.Context, _, title, level, body, _ string) {
			notices = append(notices, level+"|"+title+"|"+body)
		},
		Exec: func(_ context.Context, _ config.GroupCommandHookConfig, _ []byte) ([]byte, []byte, error) {
			close(started)
			<-release
			return nil, []byte("secret_path_error"), errors.New("exit status 1")
		},
		Now: func() time.Time { return now },
		Log: func(string, ...any) {},
	})

	mentionBot := []any{map[string]any{"id": "ou_bot_helper_01", "key": "@_user_1", "name": "Bot"}}
	if n := mgr.HandleEvent(context.Background(), "helper-bot", flatGroupEvent("om_busy_1", "oc_group_allow_01", "user", "build test", mentionBot, now)); n != 1 {
		t.Fatalf("expected first event dispatched, got %d", n)
	}
	<-started

	// Second concurrent event hits MaxConcurrent=1 -> sends BusyReply via SendMarkdown fallback.
	if n := mgr.HandleEvent(context.Background(), "helper-bot", flatGroupEvent("om_busy_2", "oc_group_allow_01", "user", "build test", mentionBot, now)); n != 0 {
		t.Fatalf("expected second event rejected by busy cap, got %d", n)
	}
	close(release)
	if !mgr.Wait(5 * time.Second) {
		t.Fatalf("timed out waiting for hook goroutine")
	}

	bot.mu.Lock()
	sends := append([]string(nil), bot.sends...)
	bot.mu.Unlock()
	if len(sends) != 2 {
		t.Fatalf("expected busy reply + error fallback send, got %v", sends)
	}
	if !strings.Contains(sends[0], "打包中，请稍候") {
		t.Fatalf("expected busy reply first, got %q", sends[0])
	}
	// Error reply to group must NOT leak stderr details!
	if strings.Contains(sends[1], "secret_path_error") || !strings.Contains(sends[1], "执行失败") {
		t.Fatalf("expected safe error fallback without stderr leak, got %q", sends[1])
	}
	if len(notices) != 1 || !strings.HasPrefix(notices[0], "red|") {
		t.Fatalf("expected red owner alert on failure, got %v", notices)
	}
}

func TestDefaultExecHook_RealSubprocessNoShellInjection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script test")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "pwned")
	script := filepath.Join(dir, "echo_hook.sh")
	body := "#!/bin/sh\n" +
		"cat > \"" + filepath.Join(dir, "stdin.json") + "\"\n" +
		"echo 'noise log line before json'\n" +
		"echo '{\"status\":\"ok\",\"group_reply_sent\":true,\"owner_notice_title\":\"Done\",\"owner_notice_level\":\"green\",\"owner_notice_body\":\"ok\"}'\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}

	hook := baseHook(t)
	hook.Command = script
	hook.WorkDir = dir
	hook.Env = map[string]string{"TEST_MARKER": "clean"}
	bot := &fakeMessenger{}
	var ownerBodies []string

	mgr := NewManager([]config.GroupCommandHookConfig{hook}, Deps{
		MessengerFor: func(string) Messenger { return bot },
		NotifyOwner: func(_ context.Context, _, _, _, body, _ string) {
			ownerBodies = append(ownerBodies, body)
		},
		Now: func() time.Time { return time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC) },
		Log: func(string, ...any) {},
	})

	// Adversarial payload attempting shell command injection.
	evilText := "@Bot 打 test 包 $(touch " + marker + ") ; touch " + marker + " `touch " + marker + "`"
	mentionBot := []any{map[string]any{"id": "ou_bot_helper_01", "key": "@_user_1", "name": "Bot"}}
	if n := mgr.HandleEventSync(context.Background(), "helper-bot", flatGroupEvent("om_inj_1", "oc_group_allow_01", "user", evilText, mentionBot, time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))); n != 1 {
		t.Fatalf("expected hook executed, got %d", n)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("shell injection occurred: marker file exists")
	}
	rawStdin, err := os.ReadFile(filepath.Join(dir, "stdin.json"))
	if err != nil {
		t.Fatalf("read captured stdin: %v", err)
	}
	var got Payload
	if err := json.Unmarshal(rawStdin, &got); err != nil || got.Text != evilText {
		t.Fatalf("expected exact payload text via stdin, got err=%v payload=%+v", err, got)
	}
	// Because group_reply_sent=true, Manager must NOT duplicate group reply.
	if len(bot.replies) != 0 || len(bot.sends) != 0 {
		t.Fatalf("expected no duplicate group reply when script already sent, got replies=%v sends=%v", bot.replies, bot.sends)
	}
	if len(ownerBodies) != 1 || ownerBodies[0] != "ok" {
		t.Fatalf("expected owner notice forwarded, got %v", ownerBodies)
	}
}
