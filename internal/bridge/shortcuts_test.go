package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
)

type fakeTieredPersona struct {
	*fakePersona
	mu            sync.Mutex
	resolvedRoles []string
	startedOpts   []persona.ConversationOptions
	startedPrompt []string
}

func (p *fakeTieredPersona) ResolveRoleExecution(_ context.Context, roleHandle string) (string, string, string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resolvedRoles = append(p.resolvedRoles, roleHandle)
	switch roleHandle {
	case "fast":
		return "agy", "gemini-helium-medium", "", true
	case "pm":
		return "agy", "gemini-4-neon-high", "", true
	case "review1":
		return "agy", "gemini-4-neon-xhigh", "", true
	default:
		return "agy", "gemini-4-neon-xhigh", "", true
	}
}

func (p *fakeTieredPersona) StartConversationWithOptions(ctx context.Context, prompt, clientMsgID string, opts persona.ConversationOptions) (string, string, error) {
	p.mu.Lock()
	p.startedOpts = append(p.startedOpts, opts)
	p.startedPrompt = append(p.startedPrompt, prompt)
	p.mu.Unlock()
	return p.fakePersona.StartConversation(ctx, prompt, clientMsgID)
}

type recordingMessenger struct {
	*fakeMessenger
	cards []map[string]any
}

func (r *recordingMessenger) SendCard(ctx context.Context, chatID string, card map[string]any) (string, error) {
	r.mu.Lock()
	r.cards = append(r.cards, card)
	r.mu.Unlock()
	return r.fakeMessenger.SendCard(ctx, chatID, card)
}

func TestRoleShortcutsRouteToTieredPersonaAndDirectives(t *testing.T) {
	base := &fakePersona{
		finalText: "只读核查结果：服务健康。",
	}
	tp := &fakeTieredPersona{fakePersona: base}
	eng, _, cmdBot, _ := newTestEngine(t, base, true)
	eng.persona = tp

	// Empty /fast sends usage hint without creating a task
	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID:      "ev_empty_fast",
		MessageID:    "om_1",
		ChatID:       "oc_1",
		ChatType:     "p2p",
		SenderOpenID: "owner_001",
		Text:         "/fast",
	})
	if err != nil || tid != "" {
		t.Fatalf("empty /fast should not spawn task: tid=%q err=%v", tid, err)
	}

	// /fast with query routes to fast role's launcher/model
	tid, err = eng.HandleMessage(t.Context(), InboundMessage{
		EventID:      "ev_fast_1",
		MessageID:    "om_2",
		ChatID:       "oc_1",
		ChatType:     "p2p",
		SenderOpenID: "owner_001",
		Text:         "/fast 查一下服务状态",
	})
	if err != nil || tid == "" {
		t.Fatalf("/fast failed: tid=%q err=%v", tid, err)
	}
	if err := eng.Drain(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	tp.mu.Lock()
	defer tp.mu.Unlock()
	if len(tp.resolvedRoles) != 1 || tp.resolvedRoles[0] != "fast" {
		t.Fatalf("expected role fast resolved, got %v", tp.resolvedRoles)
	}
	if len(tp.startedOpts) != 1 || tp.startedOpts[0].Model != "gemini-helium-medium" {
		t.Fatalf("expected gemini-helium-medium passed to persona, got %+v", tp.startedOpts)
	}
	if !strings.Contains(tp.startedPrompt[0], "@fast") || !strings.Contains(tp.startedPrompt[0], "查一下服务状态") {
		t.Fatalf("missing @fast directive in prompt: %q", tp.startedPrompt[0])
	}
	_ = cmdBot
}

func TestInlineCommandsTodoInboxHelpTriageAndCardActions(t *testing.T) {
	fp := &fakePersona{finalText: "ok"}
	eng, _, baseBot, _ := newTestEngine(t, fp, true)
	cmdBot := &recordingMessenger{fakeMessenger: baseBot}
	eng.commandBot = cmdBot

	paused := false
	groupOn := false
	autoOn := false
	vipOn := false
	completedID := ""
	triageTriggered := make(chan struct{}, 1)
	eng.SetShortcuts(ShortcutDeps{
		ListTodos: func(context.Context) ([]cards.TodoCardItem, string) {
			if completedID != "" {
				return nil, ""
			}
			return []cards.TodoCardItem{{ID: "td_1", Summary: "发接口文档给 Alice", Source: "local"}}, ""
		},
		CompleteTodo: func(_ context.Context, id, _ string) error {
			completedID = id
			return nil
		},
		InboxStatus: func(context.Context) (InboxSnapshotView, bool) {
			return InboxSnapshotView{
				Paused: paused, Pending: 2, Snoozed: 1, DebounceSec: 12, Coalesced: 5, Samples: 10, AdoptionPct: 75.0,
				GroupAtMe: groupOn, GroupSkipAtAll: true, AutoReply: autoOn, AutoReplyNotice: true, AlwaysReviewCount: 2,
				VipWatchEnabled: vipOn, VipWatchCount: 2, VipUrgentAfterMin: 10, VipFoldedCount: 1,
			}, true
		},
		SetInboxPause: func(_ context.Context, p bool) error {
			paused = p
			return nil
		},
		SetInboxGroup: func(_ context.Context, on bool) error {
			groupOn = on
			return nil
		},
		SetInboxAuto: func(_ context.Context, on bool) error {
			autoOn = on
			return nil
		},
		SetInboxVip: func(_ context.Context, on bool) error {
			vipOn = on
			return nil
		},
		TriggerTriage: func(context.Context) error {
			triageTriggered <- struct{}{}
			return nil
		},
	})

	// /help, /todo, /inbox pause, /inbox group on, /inbox auto on, /inbox vip on, /triage
	for i, cmd := range []string{"/help", "/todo", "/inbox pause", "/inbox group on", "/inbox auto on", "/inbox vip on", "/triage"} {
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{
			EventID:      "ev_cmd_" + cmd + string(rune('0'+i)),
			MessageID:    "om_c_" + string(rune('0'+i)),
			ChatID:       "oc_1",
			ChatType:     "p2p",
			SenderOpenID: "owner_001",
			Text:         cmd,
		})
		if err != nil || tid != "" {
			t.Fatalf("inline command %q failed: tid=%q err=%v", cmd, tid, err)
		}
	}
	if !paused {
		t.Fatal("/inbox pause should pause inbox")
	}
	if !groupOn {
		t.Fatal("/inbox group on should enable group @me")
	}
	if !autoOn {
		t.Fatal("/inbox auto on should enable smart auto-reply")
	}
	if !vipOn {
		t.Fatal("/inbox vip on should enable VIP group radar")
	}
	select {
	case <-triageTriggered:
	case <-time.After(2 * time.Second):
		t.Fatal("/triage did not trigger")
	}

	// Verify cards were sent for /help, /todo, /inbox pause, /inbox group on, /inbox auto on
	cmdBot.mu.Lock()
	cardJSON, _ := json.Marshal(cmdBot.cards)
	cmdBot.mu.Unlock()
	if !strings.Contains(string(cardJSON), "Lark 智能快捷指令手册") || !strings.Contains(string(cardJSON), "发接口文档给 Alice") || !strings.Contains(string(cardJSON), "已暂停") {
		t.Fatalf("missing expected shortcut cards: %s", string(cardJSON))
	}

	// Card actions: unauthorized rejected; authorized complete_todo, inbox_resume, inbox_group_off, inbox_auto_off work
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ca_bad", SenderOpenID: "ou_attacker", Kind: "complete_todo", TodoID: "td_1", TodoSource: "local",
	}); err == nil {
		t.Fatal("unauthorized complete_todo must fail")
	}
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ca_1", SenderOpenID: "owner_001", MessageID: "om_todo_card", Kind: "complete_todo", TodoID: "td_1", TodoSource: "local",
	}); err != nil || completedID != "td_1" {
		t.Fatalf("complete_todo failed: id=%q err=%v", completedID, err)
	}
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ca_2", SenderOpenID: "owner_001", MessageID: "om_inbox_card", Kind: "inbox_resume",
	}); err != nil || paused {
		t.Fatalf("inbox_resume failed: paused=%v err=%v", paused, err)
	}
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ca_3", SenderOpenID: "owner_001", MessageID: "om_inbox_card", Kind: "inbox_group_off",
	}); err != nil || groupOn {
		t.Fatalf("inbox_group_off failed: groupOn=%v err=%v", groupOn, err)
	}
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ca_4", SenderOpenID: "owner_001", MessageID: "om_inbox_card", Kind: "inbox_auto_off",
	}); err != nil || autoOn {
		t.Fatalf("inbox_auto_off failed: autoOn=%v err=%v", autoOn, err)
	}
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ca_5", SenderOpenID: "owner_001", MessageID: "om_inbox_card", Kind: "inbox_vip_off",
	}); err != nil || vipOn {
		t.Fatalf("inbox_vip_off failed: vipOn=%v err=%v", vipOn, err)
	}
}

func TestAutoRouteFastConservativeAndStructuredRoleContracts(t *testing.T) {
	// 1. Positive read-only lookups auto-route to @fast
	for _, q := range []string{
		"给我看下A2A这个群的群聊信息",
		"帮我查一下今天的服务状态",
		"看一下当前有哪些活跃会话",
		"check current queue status",
	} {
		if !ShouldAutoRouteFast(q) {
			t.Errorf("expected read-only query %q to auto-route to @fast", q)
		}
	}
	// 2. Adversarial / risky / write / complex tasks MUST stay on main (fail closed)
	for _, heavy := range []string{
		"帮我查一下这个bug怎么修并提交分支",
		"看一下这个需求方案怎么设计",
		"查一下日志然后重启一下服务",
		"帮我看下表结构并执行 sql",
		"帮我查一下\n顺便改一下文案",
		"给我看下" + strings.Repeat("很长的背景描述信息", 25),
	} {
		if ShouldAutoRouteFast(heavy) {
			t.Errorf("expected complex/write query %q to stay on main, not @fast", heavy)
		}
	}

	// 3. End-to-end Engine verification: short lookup auto-routes to @fast with observer KB isolation,
	// while /pm, /design, /dev, /review inject full structured contracts.
	base := &fakePersona{finalText: "ok"}
	tp := &fakeTieredPersona{fakePersona: base}
	eng, _, _, _ := newTestEngine(t, base, true)
	eng.persona = tp
	if _, err := eng.SetMaxConcurrent(5); err != nil {
		t.Fatal(err)
	}

	for idx, tc := range []struct {
		text     string
		wantRole string
		wantFrag string
	}{
		{"给我看下A2A这个群的群聊信息", "fast", "轻量只读快查 @fast"},
		{"/pm 梳理退款审批边界", "pm", "Given / When / Then"},
		{"/design 走查列表页原型还原度", "design", "≥90%"},
		{"/dev 修复空指针", "dev1", "S 级小改"},
		{"/review 审查支付回调改动", "review1", "返工复审闭环"},
	} {
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{
			EventID:      "ev_sc_" + string(rune('a'+idx)),
			MessageID:    "om_sc_" + string(rune('a'+idx)),
			ChatID:       "oc_sc",
			ChatType:     "p2p",
			SenderOpenID: "owner_001",
			Text:         tc.text,
		})
		if err != nil || tid == "" {
			t.Fatalf("HandleMessage(%q) failed: tid=%q err=%v", tc.text, tid, err)
		}
	}
	if err := eng.Drain(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	tp.mu.Lock()
	defer tp.mu.Unlock()
	if len(tp.startedPrompt) != 5 {
		t.Fatalf("expected 5 role-routed starts, got %d (roles=%v)", len(tp.startedPrompt), tp.resolvedRoles)
	}
	joined := strings.Join(tp.startedPrompt, "\n---\n")
	for _, want := range []string{"轻量只读快查 @fast", "Given / When / Then", "≥90%", "S 级小改", "返工复审闭环"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing structured role contract %q across prompts", want)
		}
	}
}

func TestOnTaskStartTriggersForDevSkipsReadOnlyAndFast(t *testing.T) {
	base := &fakePersona{finalText: "done"}
	eng, _, _, _ := newTestEngine(t, base, true)

	var calledTitles []string
	var mu sync.Mutex
	eng.SetShortcuts(ShortcutDeps{
		OnTaskStart: func(_ context.Context, title, prompt, role string, readOnly bool) string {
			mu.Lock()
			calledTitles = append(calledTitles, role+":"+title)
			mu.Unlock()
			return "已自动更新云效需求单状态为处理中：PROJ-101（待处理→处理中）"
		},
	})

	for idx, msgText := range []string{
		"/fast 查一下 PROJ-101 当前状态",
		"/review 审查 PROJ-101 改动",
		"/dev 开始开发 PROJ-101 结算模块",
	} {
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{
			EventID:      "ev_start_" + string(rune('a'+idx)),
			MessageID:    "om_start_" + string(rune('a'+idx)),
			ChatID:       "oc_start",
			ChatType:     "p2p",
			SenderOpenID: "owner_001",
			Text:         msgText,
		})
		if err != nil || tid == "" {
			t.Fatalf("HandleMessage(%q) failed: %v", msgText, err)
		}
	}
	if err := eng.Drain(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calledTitles) != 1 || !strings.Contains(calledTitles[0], "dev1:") || !strings.Contains(calledTitles[0], "PROJ-101") {
		t.Fatalf("OnTaskStart must fire strictly for non-readonly dev task, got %v", calledTitles)
	}
	audits := eng.store.ListAudit(20)
	foundAudit := false
	for _, a := range audits {
		if a.Kind == "req_auto_in_progress" && strings.Contains(a.Message, "PROJ-101") {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected req_auto_in_progress audit entry, got %+v", audits)
	}
}
