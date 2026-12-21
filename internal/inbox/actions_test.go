package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

func setupActionFixture(t *testing.T, taskScript string) (*Monitor, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	t.Setenv("TEST_HOME", dir)
	t.Setenv("STUDIO_INBOX_DEBOUNCE_SEC", "0")
	t.Setenv("STUDIO_INBOX_STYLE_FILE", "")
	if taskScript == "" {
		taskScript = `echo '{"ok":false,"identity":"user","error":{"type":"authorization","subtype":"missing_scope","message":"missing required scope(s): task:task:write"}}'`
	}
	script := `#!/bin/sh
cd "$TEST_HOME" || exit 1
case "$*" in
 *"auth status"*) echo '{"identities":{"user":{"status":"ready","openId":"ou_owner"}}}' ;;
 *"+messages-search"*) cat page ;;
 *"+chat-messages-list"*"oc_chat"*) cat page ;;
 *"+messages-send"*"--as bot --user-id ou_owner"*) cat >card; echo '{"ok":true,"data":{"message_id":"om_card"}}' ;;
 *"+messages-reply"*"--as user"*) cat >>sent; test ! -e fail || exit 1; echo '{"ok":true,"identity":"user","data":{"message_id":"om_out"}}' ;;
 *"task +create"*) ` + taskScript + ` ;;
 *"task +get-my-tasks"*) echo '{"ok":false,"identity":"user","error":{"subtype":"missing_scope","message":"missing required scope(s): task:task:read"}}' ;;
 *"api PATCH"*) cat >patched_card; echo '{"ok":true}' ;;
 *) exit 2 ;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	writePage(t, dir, []map[string]any{
		p2pMsg("om_a1", "ou_other", "Alice", "text", "接口文档今天能发我吗？", "2026-12-20 10:00"),
	})
	m, err := Open(t.Context(), dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.lock.Close() })
	m.syncInvestigate = true
	m.generate = func(context.Context, []lark.PrivateMessage) proposal {
		return proposal{
			Reply:    "收到你的消息啦！我这边正在核对一下接口文档的最新版本，确认完马上整理发给你，请稍等！",
			Evidence: "Codex · 同一私聊 1 条 · 仅拟稿",
		}
	}
	if err := m.scan(t.Context(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(m.data.Drafts) != 1 {
		t.Fatalf("expected 1 draft, got %d", len(m.data.Drafts))
	}
	return m, dir
}

func TestCardFormSendEditedAndStyleLearning(t *testing.T) {
	m, dir := setupActionFixture(t, "")
	d := m.data.Drafts["om_a1"]

	// Verify Card 2.0 generated structure has form + input + submit button
	cardJSON, _ := json.Marshal(cards.PrivateReply(d.Name, d.Preview, d.Reply, d.Key, "", d.Evidence))
	if !strings.Contains(string(cardJSON), `"tag":"form"`) || !strings.Contains(string(cardJSON), `"custom_reply"`) || !strings.Contains(string(cardJSON), `"form_action_type":"submit"`) {
		t.Fatalf("expected Card 2.0 form/input structure: %s", string(cardJSON))
	}

	ev := map[string]any{
		"operator_id":  "ou_owner",
		"type":         "card.action.trigger",
		"action_tag":   "button",
		"message_id":   "om_card",
		"action_value": `{"inbox":"` + d.Key + `","choice":"send_edited"}`,
		"form_value":   `{"custom_reply":"下午五点前发你。"}`,
	}
	// Fire 8 concurrent clicks -> must only send ONCE!
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.card(t.Context(), ev)
		}()
	}
	wg.Wait()

	sent, _ := os.ReadFile(filepath.Join(dir, "sent"))
	if string(sent) != "下午五点前发你。" {
		t.Fatalf("expected edited text sent once, got %q", string(sent))
	}
	if m.data.Drafts["om_a1"].Status != "已修改并发送" {
		t.Fatalf("unexpected status: %q", m.data.Drafts["om_a1"].Status)
	}
	sum := m.style.Summary(0)
	if sum.SentEdited != 1 || sum.ExamplesCount != 1 || sum.AdoptionRatePct != 100 {
		t.Fatalf("expected edited send recorded in style memory, got %+v", sum)
	}
	if m.style.data.Examples[0].Outcome != "sent_edited" || m.style.data.Examples[0].OwnerReply != "下午五点前发你。" {
		t.Fatalf("unexpected example: %+v", m.style.data.Examples[0])
	}
}

func TestAdversarialEditedSendGuardsAndSecretExclusion(t *testing.T) {
	m, dir := setupActionFixture(t, "")
	d := m.data.Drafts["om_a1"]

	// 1. Unauthorized actor blocked
	m.card(t.Context(), map[string]any{
		"operator_id":  "ou_attacker",
		"type":         "card.action.trigger",
		"action_tag":   "button",
		"message_id":   "om_card",
		"action_value": `{"inbox":"` + d.Key + `","choice":"send_edited"}`,
		"form_value":   `{"custom_reply":"恶意注入"}`,
	})
	if _, err := os.Stat(filepath.Join(dir, "sent")); !os.IsNotExist(err) {
		t.Fatal("unauthorized send_edited succeeded")
	}

	// 2. Empty & overlong edited text rejected
	if _, err := m.DecideWithText(t.Context(), d.Key, "send_edited", "", "   "); err == nil {
		t.Fatal("empty edited text must fail")
	}
	if _, err := m.DecideWithText(t.Context(), d.Key, "send_edited", "", strings.Repeat("字", 2001)); err == nil {
		t.Fatal("overlong edited text must fail")
	}

	// 3. Regular choice="send" MUST ignore form_value and send original d.Reply
	m2, dir2 := setupActionFixture(t, "")
	d2 := m2.data.Drafts["om_a1"]
	m2.card(t.Context(), map[string]any{
		"operator_id":  "ou_owner",
		"type":         "card.action.trigger",
		"action_tag":   "button",
		"message_id":   "om_card",
		"action_value": `{"inbox":"` + d2.Key + `","choice":"send"}`,
		"form_value":   `{"custom_reply":"不应覆盖原稿"}`,
	})
	sent2, _ := os.ReadFile(filepath.Join(dir2, "sent"))
	if string(sent2) != d2.Reply {
		t.Fatalf("choice=send must ignore form_value; got %q", string(sent2))
	}

	// 4. Sensitive edited text must NEVER leak into style_memory Examples
	if _, err := m.DecideWithText(t.Context(), d.Key, "send_edited", "", "临时 password=supersecret"); err != nil {
		t.Fatal(err)
	}
	if len(m.style.data.Examples) != 0 {
		t.Fatalf("secret edited text leaked into style examples: %+v", m.style.data.Examples)
	}
}

func TestRedraftShortAndAltTierRotation(t *testing.T) {
	// Pure rotation helper check
	rot := rotateChain([]string{"codex", "gemini", "glm", "qwen"}, 1)
	if strings.Join(rot, ",") != "gemini,glm,qwen,codex" {
		t.Fatalf("unexpected rotation: %v", rot)
	}

	m, _ := setupActionFixture(t, "")
	d := m.data.Drafts["om_a1"]
	var gotOpts []RedraftOpts
	m.redraft = func(_ context.Context, _ []lark.PrivateMessage, opts RedraftOpts) proposal {
		gotOpts = append(gotOpts, opts)
		if opts.ExtraHint != "" {
			return proposal{Reply: "今天下午发你。", Evidence: "Codex · 精简"}
		}
		return proposal{Reply: "好的，整理完马上同步。", Evidence: "Gemini · 换档"}
	}

	st, err := m.DecideWithText(t.Context(), d.Key, "redraft_short", "", "")
	if err != nil || st != "已精简重拟" {
		t.Fatalf("redraft_short failed: %q %v", st, err)
	}
	if m.data.Drafts["om_a1"].Reply != "今天下午发你。" || m.data.Drafts["om_a1"].Status != "pending" {
		t.Fatalf("unexpected draft after redraft_short: %+v", m.data.Drafts["om_a1"])
	}

	st, err = m.DecideWithText(t.Context(), d.Key, "redraft_alt", "", "")
	if err != nil || st != "已换档重拟" {
		t.Fatalf("redraft_alt failed: %q %v", st, err)
	}
	if m.data.Drafts["om_a1"].TierOffset != 1 || m.data.Drafts["om_a1"].Reply != "好的，整理完马上同步。" {
		t.Fatalf("unexpected draft after redraft_alt: %+v", m.data.Drafts["om_a1"])
	}
	if len(gotOpts) != 2 || gotOpts[0].ExtraHint == "" || gotOpts[1].TierOffset != 1 {
		t.Fatalf("unexpected redraft opts: %+v", gotOpts)
	}

	// Failed redraft restores pending & preserves previous reply
	m.redraft = func(context.Context, []lark.PrivateMessage, RedraftOpts) proposal { return proposal{} }
	if _, err := m.DecideWithText(t.Context(), d.Key, "redraft_short", "", ""); err == nil {
		t.Fatal("expected error on empty redraft")
	}
	if m.data.Drafts["om_a1"].Status != "pending" || m.data.Drafts["om_a1"].Reply != "好的，整理完马上同步。" {
		t.Fatalf("failed redraft corrupted draft: %+v", m.data.Drafts["om_a1"])
	}
}

func TestSnooze30mWakeAndOwnerAlreadyRepliedGuard(t *testing.T) {
	m, dir := setupActionFixture(t, "")
	d := m.data.Drafts["om_a1"]
	origKey := d.Key

	if _, err := m.DecideWithText(t.Context(), origKey, "snooze_30m", "", ""); err != nil {
		t.Fatal(err)
	}
	if m.data.Drafts["om_a1"].Status != "snoozed" {
		t.Fatalf("expected snoozed, got %+v", m.data.Drafts["om_a1"])
	}

	// 10m later: still snoozed
	now := time.Now()
	if err := m.scan(t.Context(), now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if m.data.Drafts["om_a1"].Status != "snoozed" {
		t.Fatal("woke too early")
	}

	// 35m later: wakes up to pending with fresh key & reminder prefix
	if err := m.scan(t.Context(), now.Add(35*time.Minute)); err != nil {
		t.Fatal(err)
	}
	woken := m.data.Drafts["om_a1"]
	if woken.Status != "pending" || woken.Key == origKey || !strings.Contains(woken.Evidence, "稍后提醒到期") {
		t.Fatalf("unexpected woken draft: %+v", woken)
	}

	// Adversarial: snooze again, owner replies manually before due -> must resolve cleanly without nagging
	if _, err := m.DecideWithText(t.Context(), woken.Key, "snooze_30m", "", ""); err != nil {
		t.Fatal(err)
	}
	writePage(t, dir, []map[string]any{
		p2pMsg("om_own", "ou_owner", "Owner", "text", "发你了", "2026-12-20 10:15"),
		p2pMsg("om_a1", "ou_other", "Alice", "text", "接口文档今天能发我吗？", "2026-12-20 10:00"),
	})
	if err := m.scan(t.Context(), now.Add(75*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if m.data.Drafts["om_a1"].Status != "你已回复，未代发" {
		t.Fatalf("expected owner-replied resolution on due snooze, got %+v", m.data.Drafts["om_a1"])
	}
}

func TestInvestigateFastReadonlyAndFallback(t *testing.T) {
	m, _ := setupActionFixture(t, "")
	d := m.data.Drafts["om_a1"]

	m.investigate = func(context.Context, []lark.PrivateMessage) (string, error) {
		return "接口文档 v2.3 已于今日 09:30 提交至 docs/api.md。", nil
	}
	m.redraft = func(_ context.Context, _ []lark.PrivateMessage, opts RedraftOpts) proposal {
		if !strings.Contains(opts.ExtraProof, "v2.3") {
			t.Fatalf("missing @fast proof in redraft: %+v", opts)
		}
		return proposal{Reply: "v2.3 刚更新完，我把链接发你。", Evidence: "Codex · 已附查证\n" + opts.ExtraProof}
	}
	if _, err := m.DecideWithText(t.Context(), d.Key, "investigate", "", ""); err != nil {
		t.Fatal(err)
	}
	after := m.data.Drafts["om_a1"]
	if after.Status != "pending" || after.Reply != "v2.3 刚更新完，我把链接发你。" || !strings.Contains(after.Evidence, "@fast 只读查证") {
		t.Fatalf("unexpected draft after investigate: %+v", after)
	}

	// Failure path must restore pending and keep existing reply
	m.investigate = func(context.Context, []lark.PrivateMessage) (string, error) {
		return "", errors.New("hub offline")
	}
	if _, err := m.DecideWithText(t.Context(), after.Key, "investigate", "", ""); err != nil {
		t.Fatal(err)
	}
	afterFail := m.data.Drafts["om_a1"]
	if afterFail.Status != "pending" || afterFail.Reply != "v2.3 刚更新完，我把链接发你。" || !strings.Contains(afterFail.Evidence, "hub offline") {
		t.Fatalf("unexpected draft after failed investigate: %+v", afterFail)
	}
}

func TestCreateTodoFallbackAndPauseResume(t *testing.T) {
	m, dir := setupActionFixture(t, "")
	d := m.data.Drafts["om_a1"]

	// Lark task returns missing_scope -> falls back to local 0600 todos.json and keeps draft pending!
	msg, err := m.DecideWithText(t.Context(), d.Key, "todo", "", "")
	if err != nil || !strings.Contains(msg, "本机待办") {
		t.Fatalf("unexpected todo result: %q %v", msg, err)
	}
	if m.data.Drafts["om_a1"].Status != "pending" || !strings.HasPrefix(m.data.Drafts["om_a1"].TaskCreated, "local:td_") {
		t.Fatalf("draft should remain pending with TaskCreated set: %+v", m.data.Drafts["om_a1"])
	}
	info, err := os.Stat(filepath.Join(dir, "todos.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("todos.json should be 0600, err=%v mode=%v", err, info)
	}
	// Repeat click is idempotent
	msg2, err := m.DecideWithText(t.Context(), d.Key, "todo", "", "")
	if err != nil || !strings.Contains(msg2, "已创建过待办") {
		t.Fatalf("repeat todo should be idempotent: %q %v", msg2, err)
	}

	todos, note := m.ListOpenTodos(t.Context())
	if len(todos) != 1 || note == "" {
		t.Fatalf("expected 1 local todo + scope note, got len=%d note=%q", len(todos), note)
	}
	if err := m.CompleteTodo(t.Context(), todos[0].ID, "local"); err != nil {
		t.Fatal(err)
	}
	todosAfter, _ := m.ListOpenTodos(t.Context())
	if len(todosAfter) != 0 {
		t.Fatalf("expected 0 open todos after complete, got %d", len(todosAfter))
	}

	// Pause & Resume
	if _, err := m.DecideWithText(t.Context(), "", "pause", "", ""); err != nil || !m.IsPaused() {
		t.Fatal("pause failed")
	}
	writePage(t, dir, []map[string]any{
		p2pMsg("om_a2", "ou_other", "Alice", "text", "新消息", "2026-12-20 10:05"),
	})
	if err := m.scan(t.Context(), time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, exists := m.data.Drafts["om_a2"]; exists {
		t.Fatal("paused monitor should not draft new messages")
	}
	if _, err := m.DecideWithText(t.Context(), "", "resume", "", ""); err != nil || m.IsPaused() {
		t.Fatal("resume failed")
	}
}
