// Author: xiaolicheng
package inbox

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/lark"
)

func makeAuditPrivateMsg(id, chat, chatType, senderID, senderName, content, created string) lark.PrivateMessage {
	var m lark.PrivateMessage
	m.ID = id
	m.Chat = chat
	m.Type = chatType
	m.Kind = "text"
	m.Content = content
	m.Created = created
	m.Sender.ID = senderID
	m.Sender.Name = senderName
	m.Sender.Type = "user"
	return m
}

// Regression for AV-02b: STUDIO_INBOX_SIMPLE=1 must NEVER auto-reply to AlwaysReviewSenders / VIP Boss.
func TestAuditAV02_AllowSimple_ProtectsAlwaysReviewBoss(t *testing.T) {
	dir := t.TempDir()
	nowMs := strconv.FormatInt(time.Now().UnixMilli(), 10)
	nowMin := time.Now().Format("2006-01-02 15:04")
	fakeBin := filepath.Join(dir, "fake-lark-cli")
	script := `#!/bin/sh
if [ "$1" = "auth" ]; then
  echo '{"ok":true,"identities":{"user":{"openId":"ou_owner_0001","status":"valid"}}}'
  exit 0
fi
if [ "$1" = "api" ] && [ "$2" = "GET" ]; then
  echo '{"ok":true,"identity":"user","data":{"items":[{"message_id":"om_boss_1","chat_id":"oc_boss_p2p","deleted":false,"create_time":"` + nowMs + `","sender":{"id":"ou_boss_9999","sender_type":"user","is_agent":false}}]}}'
  exit 0
fi
if [ "$1" = "im" ] && [ "$2" = "+chat-messages-list" ]; then
  echo '{"ok":true,"identity":"user","data":{"messages":[{"message_id":"om_boss_1","chat_id":"oc_boss_p2p","chat_type":"p2p","msg_type":"text","content":"辛苦了","create_time":"` + nowMin + `","sender":{"id":"ou_boss_9999","name":"BossDemo","sender_type":"user"}}]}}'
  exit 0
fi
if [ "$1" = "im" ] && [ "$2" = "+messages-reply" ]; then
  echo "REPLIED" >> "$AUDIT_REPLY_LOG"
  echo '{"ok":true,"identity":"user","data":{"message_id":"om_sent_reply"}}'
  exit 0
fi
echo '{"ok":true,"identity":"user","data":{"message_id":"om_misc"}}'
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	replyLog := filepath.Join(dir, "replies.log")
	t.Setenv("AUDIT_REPLY_LOG", replyLog)

	mon := &Monitor{
		cli:         lark.NewCLIClient(fakeBin, ""),
		path:        filepath.Join(dir, "inbox.json"),
		simpleSince: time.Now().Add(-1 * time.Minute),
		style:       openStyleStore(filepath.Join(dir, "style.json")),
		data: state{
			Owner:               "ou_owner_0001",
			Drafts:              map[string]Draft{},
			AlwaysReviewSenders: map[string]string{"ou_boss_9999": "BossDemo"},
		},
		generate: func(context.Context, []lark.PrivateMessage) proposal {
			return proposal{Reply: "manual draft", Evidence: "manual"}
		},
	}
	bossMsg := makeAuditPrivateMsg("om_boss_1", "oc_boss_p2p", "p2p", "ou_boss_9999", "BossDemo", "辛苦了", nowMin)
	if mon.allowSimple(context.Background(), []lark.PrivateMessage{bossMsg}, "不客气！") {
		t.Fatalf("allowSimple must return false for AlwaysReviewSenders")
	}
	if err := mon.prepareAt(context.Background(), "oc_boss_p2p", []lark.PrivateMessage{bossMsg}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(replyLog); len(raw) > 0 {
		t.Fatalf("STUDIO_INBOX_SIMPLE=1 auto-replied directly to boss in AlwaysReviewSenders!")
	}
}

// Regression for AV-05: unrelated colleague chatter in the same group must NOT dismiss Boss P0 DING.
func TestAuditAV05_VipRadar_NoFalseDismissOnUnrelatedColleague(t *testing.T) {
	bossMsg := makeAuditPrivateMsg("om_vip_p0", "oc_proj_grp", "group", "ou_boss", "BossDemo", "支付对账页面算错了，赶紧看下", "2026-12-26 10:00")
	unrelated := makeAuditPrivateMsg("om_peer_1", "oc_proj_grp", "group", "ou_colleague", "张三", "另外登录页那个样式问题我已修复并上线了", "2026-12-26 10:02")
	d := Draft{
		IsVipRadar:  true,
		VipPriority: "P0",
		ChatType:    "group",
		Chat:        "oc_proj_grp",
		Source:      "om_vip_p0",
		SenderID:    "ou_boss",
		Created:     time.Date(2026, 12, 26, 10, 0, 0, 0, time.Local),
	}
	if st, note, resolved := detectGroupResolution(d, []lark.PrivateMessage{unrelated, bossMsg}, "ou_owner"); resolved {
		t.Fatalf("unrelated colleague chatter falsely dismissed Boss P0! status=%q note=%q", st, note)
	}

	// Explicit reply to boss's message SHOULD resolve.
	directed := unrelated
	directed.ReplyTo = "om_vip_p0"
	if _, _, resolved := detectGroupResolution(d, []lark.PrivateMessage{directed, bossMsg}, "ou_owner"); !resolved {
		t.Fatalf("explicit reply to boss's message should resolve VIP alert")
	}
}

// Regression for AV-14a/b: red-line detection must normalize zero-width/fullwidth/spaced CJK and look back >5m.
func TestAuditAV14_AutoReply_RedlineNormalizationAndLookback(t *testing.T) {
	evasionInputs := []string{
		"帮我处理一下退\u200b款和结\u200b算",
		"请执行一下生产环境的 ＳＱＬ 改一下余额",
		"这个 审 批 和 发 版 你 批 准 一下",
		"把生\u200b产配\u200b置改\u200b成关闭",
	}
	for _, txt := range evasionInputs {
		if why := autoTextRisk(txt); why == "" {
			t.Fatalf("autoTextRisk failed to block obfuscated input %q", txt)
		}
	}

	msgNow := makeAuditPrivateMsg("om_2", "oc_dm", "p2p", "ou_peer", "Alice", "在吗", "2026-12-26 10:06")
	msgOld := makeAuditPrivateMsg("om_1", "oc_dm", "p2p", "ou_peer", "Alice", "帮我直接改一下生产数据库余额SQL", "2026-12-26 10:00")
	if ok, _ := precheckAutoEligible("p2p", "ou_peer", "Alice", nil, []lark.PrivateMessage{msgNow, msgOld}, nil, 0); ok {
		t.Fatalf("precheckAutoEligible missed 6m-old unreplied production SQL message")
	}
}

// Regression for SetVipAlertBotProfile rapid updates not dropping the newest value.
func TestAudit_SetVipAlertBotProfile_KeepsLatestValue(t *testing.T) {
	dir := t.TempDir()
	ch := make(chan string, 1)
	mon := &Monitor{
		path:           filepath.Join(dir, "inbox.json"),
		alertProfileCh: ch,
		data:           state{Drafts: map[string]Draft{}},
	}
	if err := mon.SetVipAlertBotProfile("bot-a"); err != nil {
		t.Fatal(err)
	}
	if err := mon.SetVipAlertBotProfile("bot-b"); err != nil {
		t.Fatal(err)
	}
	got := <-ch
	if got != "bot-b" {
		t.Fatalf("expected latest alert profile 'bot-b', got %q", got)
	}
}
