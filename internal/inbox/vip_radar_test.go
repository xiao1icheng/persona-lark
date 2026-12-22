// Author: xiaolicheng
package inbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

func setupVipRadarFixture(t *testing.T) (*Monitor, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	t.Setenv("TEST_HOME", dir)
	t.Setenv("STUDIO_INBOX_DEBOUNCE_SEC", "0")
	t.Setenv("STUDIO_INBOX_STYLE_FILE", "")
	t.Setenv("STUDIO_INBOX_SIMPLE", "0")
	t.Setenv("STUDIO_INBOX_DRAFTER", "rules")
	script := `#!/bin/sh
cd "$TEST_HOME" || exit 1
echo "$*" >> cli_calls
case "$*" in
 *"auth status"*) echo '{"identities":{"user":{"status":"ready","openId":"ou_owner"}}}' ;;
 *"+messages-search"*"--sender "*) cat vip_group_page ;;
 *"+messages-search"*"--chat-type group"*) cat group_page ;;
 *"+messages-search"*"--chat-type p2p"*) cat p2p_page ;;
 *"+chat-messages-list"*)
   for a in "$@"; do
     case "$a" in
       oc_*) chat="$a" ;;
     esac
   done
   if [ -f "recent_${chat}" ]; then cat "recent_${chat}"; else cat vip_group_page; fi ;;
 *"+messages-send"*"--msg-type interactive"*)
   echo "$*" >> card_send_args
   cat >card
   echo '{"ok":true,"data":{"message_id":"om_vip_card"}}' ;;
 *"+messages-send"*"--text -"*) cat >>notice; echo '{"ok":true,"data":{"message_id":"om_notice"}}' ;;
 *"+messages-reply"*"--as user"*)
   echo "$*" >> reply_args
   cat >>sent
   echo '{"ok":true,"identity":"user","data":{"message_id":"om_out"}}' ;;
 *"im messages urgent_app"*)
   echo "$*" >> urgent_calls
   if [ -f urgent_fail ]; then
     echo '{"ok":false,"error":{"type":"missing_scope","message":"missing im:message.urgent"}}' >&2
     exit 3
   fi
   echo '{"ok":true,"data":{"invalid_user_id_list":[]}}' ;;
 *"api PATCH"*)
   echo "$*" >> patch_args
   cat >patched_card
   echo '{"ok":true}' ;;
 *"im reactions create"*)
   echo "$*" >> reactions
   echo '{"ok":true,"identity":"user","data":{"operator":{"operator_id":"ou_owner"},"reaction_type":{"emoji_type":"OK"}}}' ;;
 *"task tasks create"*|*"task +create"*)
   echo '{"ok":false,"error":{"type":"missing_scope"}}' >&2
   exit 3 ;;
 *) exit 2 ;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	empty := map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{}}}
	writeJSONFile(t, filepath.Join(dir, "p2p_page"), empty)
	writeJSONFile(t, filepath.Join(dir, "group_page"), empty)
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), empty)

	m, err := Open(t.Context(), dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.lock.Close() })
	m.syncInvestigate = true
	return m, dir
}

func TestVipRadarNonAtMeDissatisfactionCreatesP0RedCardAndNeverAutoReplies(t *testing.T) {
	m, dir := setupVipRadarFixture(t)
	if err := m.SetAutoReply(true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetGroupAtMe(true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetGroupAckMode("react"); err != nil {
		t.Fatal(err)
	}
	if err := m.AddAlwaysReviewSender("ou_boss1", "Boss Alpha"); err != nil {
		t.Fatal(err)
	}
	// Turning VIP watch on with empty VIP list must auto-seed from AlwaysReviewSenders.
	if err := m.SetVipWatchEnabled(true); err != nil {
		t.Fatal(err)
	}
	if len(m.data.VipWatchSenders) != 1 || m.data.VipWatchSenders["ou_boss1"] != "Boss Alpha" {
		t.Fatalf("expected auto-seed from AlwaysReviewSenders, got %+v", m.data.VipWatchSenders)
	}

	now := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	msg := groupMsg("om_boss_1", "oc_proj1", "产品交付群", "ou_boss1", "Boss Alpha", "这个列表页导出太慢了，而且字段和上周对的不一样", now.Add(-10*time.Second).Format(time.RFC3339), nil)
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	writeJSONFile(t, filepath.Join(dir, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})

	if err := m.scan(t.Context(), now); err != nil {
		t.Fatalf("scan failed: %v", err)
	}

	d, ok := m.data.Drafts["om_boss_1"]
	if !ok {
		t.Fatalf("expected VIP radar draft for non-@me boss complaint, drafts=%+v", m.data.Drafts)
	}
	if !d.IsVipRadar || d.VipPriority != "P0" || d.VipCategory != "dissatisfaction" {
		t.Fatalf("expected P0 dissatisfaction VIP draft, got %+v", d)
	}
	if d.Status != "pending" {
		t.Fatalf("VIP draft must NEVER auto-reply or auto-react, status=%q", d.Status)
	}
	if d.UrgentDueAt.IsZero() || !d.UrgentDueAt.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("expected 10m urgent due deadline, got %v (now=%v)", d.UrgentDueAt, now)
	}
	// Verify no auto-reply or reaction occurred.
	if _, err := os.Stat(filepath.Join(dir, "sent")); err == nil {
		t.Fatal("VIP message must never trigger auto-send")
	}
	if _, err := os.Stat(filepath.Join(dir, "reactions")); err == nil {
		t.Fatal("VIP message must never trigger auto-reaction")
	}

	// Verify RED Card 2.0 + official AppLink open_url button rendered.
	rawCard, err := os.ReadFile(filepath.Join(dir, "card"))
	if err != nil {
		t.Fatalf("expected radar card sent: %v", err)
	}
	cardStr := string(rawCard)
	if !strings.Contains(cardStr, `"template":"red"`) {
		t.Fatalf("expected red P0 radar card template, got %s", cardStr)
	}
	if !strings.Contains(cardStr, `https://applink.larksuite.com/client/chat/open?openChatId=oc_proj1`) {
		t.Fatalf("expected official Lark chat AppLink button, got %s", cardStr)
	}
}

func TestVipRadarAdversarialShortComplaintsAndScreenshotsNeverDropped(t *testing.T) {
	// 1. Short negative complaints must NEVER match pure noise.
	for _, txt := range []string{"不行", "不对", "太慢", "怪怪的", "还是旧的", "wrong", "slow", "不对劲", "有问题"} {
		burst := []lark.PrivateMessage{{
			ID:      "om_x",
			Chat:    "oc_g",
			Type:    "group",
			Kind:    "text",
			Content: txt,
		}}
		burst[0].Sender.ID = "ou_boss1"
		burst[0].Sender.Type = "user"
		if noise, _ := isVipPureNoise(burst, nil, "ou_owner"); noise {
			t.Fatalf("short complaint %q was falsely marked as pure noise", txt)
		}
		// Even if a buggy model returned P2, enforceVipSafetyFloors must upgrade to P0!
		floored := enforceVipSafetyFloors(vipTriageResult{Level: "P2", Category: "noise"}, burst, vipTriageOpts{OwnerID: "ou_owner"})
		if floored.Level != "P0" {
			t.Fatalf("safety floor failed to protect complaint %q: got %+v", txt, floored)
		}
	}

	// 2. Screenshot followed by neutral text ("看下") retains attachment and cannot be dropped as P2.
	t0 := time.Now().UTC()
	imgMsg := lark.PrivateMessage{ID: "om_img", Chat: "oc_g", Type: "group", Kind: "image", Content: "![img](img_v2_abc)", Created: t0.Add(-5 * time.Second).Format(time.RFC3339)}
	imgMsg.Sender.ID = "ou_boss1"
	imgMsg.Sender.Type = "user"
	txtMsg := lark.PrivateMessage{ID: "om_txt", Chat: "oc_g", Type: "group", Kind: "text", Content: "收到", Created: t0.Format(time.RFC3339)}
	txtMsg.Sender.ID = "ou_boss1"
	txtMsg.Sender.Type = "user"
	history := []lark.PrivateMessage{txtMsg, imgMsg}
	burst := vipBurstMessages(history)
	atts := collectBurstAttachments(burst)
	if len(atts) == 0 || atts[0] != "图片" {
		t.Fatalf("expected burst attachments to capture preceding screenshot, got %+v", atts)
	}
	if noise, _ := isVipPureNoise(burst, atts, "ou_owner"); noise {
		t.Fatal("burst containing screenshot must never be treated as pure noise")
	}
	floored := enforceVipSafetyFloors(vipTriageResult{Level: "P2", Category: "noise"}, burst, vipTriageOpts{OwnerID: "ou_owner", Attachments: atts})
	if floored.Level != "P1" || floored.Category != "attachment" {
		t.Fatalf("expected screenshot burst safety floor to upgrade P2 -> P1 attachment, got %+v", floored)
	}

	// 3. Standalone sticker with no text is pure noise (P2), whereas sticker + complaint is NOT noise.
	stickerMsg := lark.PrivateMessage{ID: "om_stk", Chat: "oc_g", Type: "group", Kind: "sticker", Content: "[sticker]", Created: t0.Format(time.RFC3339)}
	stickerMsg.Sender.ID = "ou_boss1"
	stickerMsg.Sender.Type = "user"
	if noise, _ := isVipPureNoise([]lark.PrivateMessage{stickerMsg}, nil, "ou_owner"); !noise {
		t.Fatal("standalone sticker with no text/complaint should fold as pure noise")
	}
	angryTxt := lark.PrivateMessage{ID: "om_ang", Chat: "oc_g", Type: "group", Kind: "text", Content: "这个不对", Created: t0.Add(3 * time.Second).Format(time.RFC3339)}
	angryTxt.Sender.ID = "ou_boss1"
	angryTxt.Sender.Type = "user"
	if noise, _ := isVipPureNoise([]lark.PrivateMessage{stickerMsg, angryTxt}, nil, "ou_owner"); noise {
		t.Fatal("sticker paired with complaint text must NOT fold as noise")
	}
}

func TestVipRadarPureAckFoldedIdempotentlyWithZeroLLM(t *testing.T) {
	m, dir := setupVipRadarFixture(t)
	if err := m.AddVipWatchSender("ou_boss1", "Boss Alpha"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetVipWatchEnabled(true); err != nil {
		t.Fatal(err)
	}
	triageCalls := 0
	m.vipTriage = func(ctx context.Context, history []lark.PrivateMessage, opts vipTriageOpts) vipTriageResult {
		triageCalls++
		return triageVipGroupMessage(ctx, history, StylePromptContext{}, opts)
	}

	now := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	ackMsg := groupMsg("om_ack_1", "oc_proj1", "产品交付群", "ou_boss1", "Boss Alpha", "好的 收到", now.Add(-5*time.Second).Format(time.RFC3339), nil)
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{ackMsg}}})
	writeJSONFile(t, filepath.Join(dir, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{ackMsg}}})

	if err := m.scan(t.Context(), now); err != nil {
		t.Fatalf("scan 1 failed: %v", err)
	}
	if len(m.data.Drafts) != 0 {
		t.Fatalf("pure ack must not create draft card, got %+v", m.data.Drafts)
	}
	if len(m.data.VipFoldedLog) != 1 || m.data.VipFolded["om_ack_1"].IsZero() {
		t.Fatalf("expected 1 folded entry, log=%+v map=%+v", m.data.VipFoldedLog, m.data.VipFolded)
	}

	// Second overlapping scan returning same message must skip completely (0 duplicate folds).
	if err := m.scan(t.Context(), now.Add(20*time.Second)); err != nil {
		t.Fatalf("scan 2 failed: %v", err)
	}
	if triageCalls != 1 || len(m.data.VipFoldedLog) != 1 {
		t.Fatalf("overlapping scan re-processed folded VIP msg: calls=%d log=%d", triageCalls, len(m.data.VipFoldedLog))
	}
}

func TestVipRadarDeduplicatesWhenAlsoReturnedByGroupAtMe(t *testing.T) {
	m, dir := setupVipRadarFixture(t)
	if err := m.SetGroupAtMe(true); err != nil {
		t.Fatal(err)
	}
	if err := m.AddVipWatchSender("ou_boss1", "Boss Alpha"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetVipWatchEnabled(true); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	atMsg := groupMsg("om_dup_1", "oc_proj1", "产品交付群", "ou_boss1", "Boss Alpha", "@_user_1 这个页面排版错位了", now.Add(-5*time.Second).Format(time.RFC3339), []map[string]any{
		{"id": "ou_owner", "key": "@_user_1", "name": "Owner"},
	})
	page := map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{atMsg}}}
	writeJSONFile(t, filepath.Join(dir, "group_page"), page)
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), page)
	writeJSONFile(t, filepath.Join(dir, "recent_oc_proj1"), page)

	if err := m.scan(t.Context(), now); err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	rawSendArgs, err := os.ReadFile(filepath.Join(dir, "card_send_args"))
	if err != nil {
		t.Fatalf("expected card sent: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawSendArgs)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 VIP radar card despite dual search match, got %d sends", len(lines))
	}
	if d := m.data.Drafts["om_dup_1"]; !d.IsVipRadar || d.VipPriority != "P0" {
		t.Fatalf("expected upgraded P0 VIP draft, got %+v", d)
	}
}

func TestVipRadarP0UrgentEscalationIdempotentAndCancelledByOwnerReply(t *testing.T) {
	// Case A: Unresponded P0 fires urgent_app once after 10m and never double-fires.
	m, dir := setupVipRadarFixture(t)
	_ = m.AddVipWatchSender("ou_boss1", "Boss Alpha")
	_ = m.SetVipWatchEnabled(true)

	t0 := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	msg := groupMsg("om_urg_1", "oc_proj1", "产品交付群", "ou_boss1", "Boss Alpha", "这个接口逻辑不对，今天要改", t0.Add(-5*time.Second).Format(time.RFC3339), nil)
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	writeJSONFile(t, filepath.Join(dir, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})

	if err := m.scan(t.Context(), t0); err != nil {
		t.Fatal(err)
	}
	// Before deadline (+5m): must NOT DING.
	m.checkVipUrgentEscalations(t.Context(), t0.Add(5*time.Minute))
	if _, err := os.Stat(filepath.Join(dir, "urgent_calls")); err == nil {
		t.Fatal("must not DING before 10m deadline")
	}
	// At +10m: must DING once.
	m.checkVipUrgentEscalations(t.Context(), t0.Add(10*time.Minute))
	b, err := os.ReadFile(filepath.Join(dir, "urgent_calls"))
	if err != nil {
		t.Fatalf("expected urgent_app call at +10m: %v", err)
	}
	if len(strings.Split(strings.TrimSpace(string(b)), "\n")) != 1 {
		t.Fatalf("expected exactly 1 urgent call, got: %s", string(b))
	}
	// At +12m: must NOT double-DING.
	m.checkVipUrgentEscalations(t.Context(), t0.Add(12*time.Minute))
	b2, _ := os.ReadFile(filepath.Join(dir, "urgent_calls"))
	if len(strings.Split(strings.TrimSpace(string(b2)), "\n")) != 1 {
		t.Fatalf("expected idempotent single urgent call, got: %s", string(b2))
	}
	if d := m.data.Drafts["om_urg_1"]; d.UrgentSentAt.IsZero() || d.UrgentChan != "app" {
		t.Fatalf("expected UrgentSentAt and UrgentChan=app persisted, got %+v", d)
	}

	// Case B: Owner replies before deadline -> card resolves, ZERO DING.
	m2, dir2 := setupVipRadarFixture(t)
	_ = m2.AddVipWatchSender("ou_boss1", "Boss Alpha")
	_ = m2.SetVipWatchEnabled(true)
	writeJSONFile(t, filepath.Join(dir2, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	writeJSONFile(t, filepath.Join(dir2, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	if err := m2.scan(t.Context(), t0); err != nil {
		t.Fatal(err)
	}
	ownerReply := groupMsg("om_own_1", "oc_proj1", "产品交付群", "ou_owner", "Owner", "收到，我马上改", t0.Add(3*time.Minute).Format(time.RFC3339), nil)
	writeJSONFile(t, filepath.Join(dir2, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{ownerReply, msg}}})

	m2.checkVipUrgentEscalations(t.Context(), t0.Add(11*time.Minute))
	if _, err := os.Stat(filepath.Join(dir2, "urgent_calls")); err == nil {
		t.Fatal("must NOT DING when owner already replied in group")
	}
	if d := m2.data.Drafts["om_urg_1"]; d.Status != "你已回复，未代发" {
		t.Fatalf("expected resolved status after owner reply, got %q", d.Status)
	}
}

func TestVipRadarDedicatedAlertBotProfileAndActions(t *testing.T) {
	m, dir := setupVipRadarFixture(t)
	_ = m.AddVipWatchSender("ou_boss1", "Boss Alpha")
	_ = m.SetVipWatchEnabled(true)
	if err := m.SetVipAlertBotProfile("vip-radar-bot"); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	msg := groupMsg("om_bot_1", "oc_proj1", "产品交付群", "ou_boss1", "Boss Alpha", "这里为什么报错了", t0.Add(-5*time.Second).Format(time.RFC3339), nil)
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	writeJSONFile(t, filepath.Join(dir, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})

	if err := m.scan(t.Context(), t0); err != nil {
		t.Fatal(err)
	}
	sendArgs, _ := os.ReadFile(filepath.Join(dir, "card_send_args"))
	if !strings.Contains(string(sendArgs), "--profile vip-radar-bot") {
		t.Fatalf("expected dedicated alert bot profile on card send, got %s", string(sendArgs))
	}

	// Create todo from VIP draft -> summary carries [老板反馈] prefix.
	d := m.data.Drafts["om_bot_1"]
	if _, err := m.DecideWithText(t.Context(), d.Key, "todo", d.Card, ""); err != nil {
		t.Fatalf("todo action failed: %v", err)
	}
	todos := m.todos.ListOpen()
	if len(todos) != 1 || !strings.HasPrefix(todos[0].Summary, "[老板反馈]") {
		t.Fatalf("expected VIP prefixed todo, got %+v", todos)
	}

	// Switch alert bot profile back to empty AFTER card was sent -> DING & patch must still use recorded d.AlertProfile ("vip-radar-bot")!
	if err := m.SetVipAlertBotProfile(""); err != nil {
		t.Fatal(err)
	}
	m.checkVipUrgentEscalations(t.Context(), t0.Add(11*time.Minute))
	urgArgs, _ := os.ReadFile(filepath.Join(dir, "urgent_calls"))
	if !strings.Contains(string(urgArgs), "--profile vip-radar-bot") {
		t.Fatalf("expected urgent_app to use original card's AlertProfile, got %s", string(urgArgs))
	}

	// Send edited reply -> must use owner's user profile ("--profile test"), not vip-radar-bot.
	if _, err := m.DecideWithText(t.Context(), d.Key, "send_edited", d.Card, "收到，我马上定位下报错原因"); err != nil {
		t.Fatalf("send_edited failed: %v", err)
	}
	replyArgs, _ := os.ReadFile(filepath.Join(dir, "reply_args"))
	if !strings.Contains(string(replyArgs), "--profile test") {
		t.Fatalf("expected user reply to use owner's profile, got %s", string(replyArgs))
	}
}

func TestVipRadarMuteVipChatDoesNotMuteNormalGroupAtMeAndResolvesKnownNames(t *testing.T) {
	m, dir := setupVipRadarFixture(t)
	_ = m.AddAlwaysReviewSender("ou_boss2", "Boss Beta")
	// Resolve by display name from AlwaysReviewSenders.
	if err := m.AddVipWatchSender("Boss Beta", "Boss Beta"); err != nil {
		t.Fatalf("expected name resolution from AlwaysReviewSenders: %v", err)
	}
	if m.data.VipWatchSenders["ou_boss2"] != "Boss Beta" {
		t.Fatalf("expected resolved ou_boss2, got %+v", m.data.VipWatchSenders)
	}
	// Unknown non-ou_ name must error cleanly rather than silently storing broken key.
	if err := m.AddVipWatchSender("Unknown Person", "Unknown Person"); err == nil {
		t.Fatal("expected error for unresolved non-ou_ sender")
	}

	// Mute chat from VIP radar only -> normal GroupAtMe still works!
	_ = m.SetGroupAtMe(true)
	_ = m.SetVipWatchEnabled(true)
	_ = m.MuteVipChat("oc_noisy", "水群")

	now := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	vipMsg := groupMsg("om_v_muted", "oc_noisy", "水群", "ou_boss2", "Boss Beta", "这个界面有点奇怪", now.Add(-10*time.Second).Format(time.RFC3339), nil)
	colleagueAtMe := groupMsg("om_c_atme", "oc_noisy", "水群", "ou_colleague", "Colleague", "@_user_1 帮我确认下参数", now.Add(-5*time.Second).Format(time.RFC3339), []map[string]any{
		{"id": "ou_owner", "key": "@_user_1", "name": "Owner"},
	})
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{vipMsg}}})
	writeJSONFile(t, filepath.Join(dir, "group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{colleagueAtMe}}})
	writeJSONFile(t, filepath.Join(dir, "recent_oc_noisy"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{colleagueAtMe, vipMsg}}})

	if err := m.scan(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if _, exists := m.data.Drafts["om_v_muted"]; exists {
		t.Fatal("VIP message in vip-muted chat should have been skipped")
	}
	if d, exists := m.data.Drafts["om_c_atme"]; !exists || d.IsVipRadar {
		t.Fatalf("normal colleague @me in vip-muted chat should still create normal draft, got %+v", m.data.Drafts)
	}
}

func TestParseVipTriageOutputAndFailOpen(t *testing.T) {
	raw := "LEVEL: P0\nCATEGORY: dissatisfaction\nSUMMARY: 老板反馈报表导出字段和上周对齐不一致。\nREPLY: 收到，我马上核对导出字段配置，一会儿同步。"
	res, ok := parseVipTriageOutput(raw)
	if !ok || res.Level != "P0" || res.Category != "dissatisfaction" || res.Reply == "" || !strings.Contains(res.Summary, "导出字段") {
		t.Fatalf("unexpected parsed result: ok=%v res=%+v", ok, res)
	}
	// Reply containing forbidden word "老大" must be stripped safely while keeping alert intact.
	badReply := "LEVEL: P1\nCATEGORY: requirement\nSUMMARY: 希望优化列表筛选。\nREPLY: 老大收到，我马上看。"
	res2, ok := parseVipTriageOutput(badReply)
	if !ok || res2.Level != "P1" || res2.Reply != "" {
		t.Fatalf("expected forbidden reply stripped safely, got ok=%v res=%+v", ok, res2)
	}
	// Malformed output must fail parsing so caller falls back to fail-open heuristic (never P2).
	if _, ok := parseVipTriageOutput("sorry I cannot classify this"); ok {
		t.Fatal("expected malformed output to return ok=false")
	}
}

func TestVipRadarSnoozeResetsUrgentDeadlineAndMissingScopeDegradesGracefully(t *testing.T) {
	// 1. Snooze pauses DING while snoozed, and waking up resets a fresh +10m deadline.
	m, dir := setupVipRadarFixture(t)
	_ = m.AddVipWatchSender("ou_boss1", "Boss Alpha")
	_ = m.SetVipWatchEnabled(true)

	t0 := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	msg := groupMsg("om_snz_1", "oc_proj1", "产品交付群", "ou_boss1", "Boss Alpha", "这个页面加载太慢了", t0.Add(-5*time.Second).Format(time.RFC3339), nil)
	writeJSONFile(t, filepath.Join(dir, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	writeJSONFile(t, filepath.Join(dir, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})

	if err := m.scan(t.Context(), t0); err != nil {
		t.Fatal(err)
	}
	d := m.data.Drafts["om_snz_1"]
	if _, err := m.DecideWithText(t.Context(), d.Key, "snooze_30m", d.Card, ""); err != nil {
		t.Fatal(err)
	}
	// At +15m (past original +10m deadline), card is still snoozed -> must NOT DING!
	m.checkVipUrgentEscalations(t.Context(), t0.Add(15*time.Minute))
	if _, err := os.Stat(filepath.Join(dir, "urgent_calls")); err == nil {
		t.Fatal("snoozed P0 VIP card must not fire DING")
	}
	// Wake snoozed card after SnoozeUntil -> must refresh UrgentDueAt to wake+10m, NOT immediate DING!
	wakeAt := m.data.Drafts["om_snz_1"].SnoozeUntil.Add(time.Minute)
	m.wakeSnoozed(t.Context(), wakeAt)
	woken := m.data.Drafts["om_snz_1"]
	if woken.Status != "pending" || !woken.UrgentDueAt.Equal(wakeAt.Add(10*time.Minute)) {
		t.Fatalf("expected woken P0 VIP draft to reset UrgentDueAt=+10m, got %+v", woken)
	}
	m.checkVipUrgentEscalations(t.Context(), wakeAt.Add(2*time.Minute))
	if _, err := os.Stat(filepath.Join(dir, "urgent_calls")); err == nil {
		t.Fatal("woken P0 VIP card must wait full 10m before DING")
	}

	// 2. Missing im:message.urgent scope degrades gracefully and marks UrgentSentAt to avoid retry storm.
	if err := os.WriteFile(filepath.Join(dir, "urgent_fail"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	m.checkVipUrgentEscalations(t.Context(), wakeAt.Add(11*time.Minute))
	afterErr := m.data.Drafts["om_snz_1"]
	if afterErr.UrgentSentAt.IsZero() || !strings.Contains(afterErr.UrgentChan, "im:message.urgent") {
		t.Fatalf("expected graceful missing_scope hint and idempotency stamp, got %+v", afterErr)
	}

	// 3. VipUrgentAfterMin == 0 disables urgent timer completely.
	m3, dir3 := setupVipRadarFixture(t)
	_ = m3.AddVipWatchSender("ou_boss1", "Boss Alpha")
	_ = m3.SetVipWatchEnabled(true)
	if err := m3.SetVipUrgentAfterMin(0); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir3, "vip_group_page"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	writeJSONFile(t, filepath.Join(dir3, "recent_oc_proj1"), map[string]any{"ok": true, "identity": "user", "data": map[string]any{"messages": []any{msg}}})
	if err := m3.scan(t.Context(), t0); err != nil {
		t.Fatal(err)
	}
	if !m3.data.Drafts["om_snz_1"].UrgentDueAt.IsZero() {
		t.Fatalf("expected zero UrgentDueAt when VipUrgentAfterMin==0, got %v", m3.data.Drafts["om_snz_1"].UrgentDueAt)
	}
	m3.checkVipUrgentEscalations(t.Context(), t0.Add(30*time.Minute))
	if _, err := os.Stat(filepath.Join(dir3, "urgent_calls")); err == nil {
		t.Fatal("must never DING when VipUrgentAfterMin==0")
	}
}
