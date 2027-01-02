package triage

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type spyCommandBot struct {
	sentChatID string
	sentCards  []map[string]any
	nextMsgID  string
}

func (s *spyCommandBot) SendCard(_ context.Context, chatID string, card map[string]any) (string, error) {
	s.sentChatID = chatID
	s.sentCards = append(s.sentCards, card)
	if s.nextMsgID != "" {
		return s.nextMsgID, nil
	}
	return "om_triage_card_1", nil
}
func (s *spyCommandBot) ReplyCard(context.Context, string, map[string]any, bool) (string, error) {
	return "om_reply", nil
}
func (s *spyCommandBot) SendText(context.Context, string, string) (string, error) {
	return "om_txt", nil
}
func (s *spyCommandBot) PatchCard(context.Context, string, map[string]any) error { return nil }

type stubPersonaVerifier struct {
	gotPrompt string
	replyJSON string
	lastMsgID string
}

func (s *stubPersonaVerifier) StartConversation(_ context.Context, prompt, clientMsgID string) (string, string, error) {
	s.gotPrompt = prompt
	s.lastMsgID = clientMsgID
	return "m1", "s1", nil
}
func (s *stubPersonaVerifier) SendMessage(context.Context, string, string, string, string) error { return nil }
func (s *stubPersonaVerifier) GetItems(context.Context, string, string, int) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{}, nil
}
func (s *stubPersonaVerifier) GetLatestTurnItems(context.Context, string, string) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{
		Items: []persona.Item{
			{Role: "user", Kind: "text", ClientMsgID: s.lastMsgID, Text: "req"},
			{Role: "assistant", Kind: "text", Text: s.replyJSON},
		},
	}, nil
}
func (s *stubPersonaVerifier) ListSessions(context.Context, int) ([]persona.SessionSummary, error) {
	return []persona.SessionSummary{{SessionID: "s1", MachineID: "m1", Status: "done"}}, nil
}
func (s *stubPersonaVerifier) ListInteractions(context.Context) ([]persona.Interaction, error) { return nil, nil }
func (s *stubPersonaVerifier) ResolveInteraction(context.Context, string, map[string]any) error { return nil }
func (s *stubPersonaVerifier) ListTaskPlans(context.Context, string) ([]persona.TaskPlan, error) { return nil, nil }
func (s *stubPersonaVerifier) StartTaskPlan(context.Context, string) error   { return nil }
func (s *stubPersonaVerifier) DismissTaskPlan(context.Context, string) error { return nil }

func TestPersonaBackedTriageAndMalformedFallback(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.Knowledge = []config.KnowledgeSource{
		{ID: "k1", Title: "研发核验库", Type: "wiki_space", Token: "sp_obs", Roles: []string{"observer"}, Enabled: true},
		{ID: "k2", Title: "私密财务表", Type: "base", Token: "base_priv", Roles: []string{"main"}, Enabled: true},
	}
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	items := []RawInboxItem{
		{Source: "group", Title: "字段对齐", Body: "需要接口确认"},
		{Source: "dm", Title: "老需求", Body: "随便聊聊"},
	}

	stub := &stubPersonaVerifier{
		replyJSON: `[{"category":"decision","evidence":"PR #42 尚未合并","proposed_reply":"已确认字段映射"},{"category":"resolved","evidence":"已上线关闭","proposed_reply":""}]`,
	}
	rep, err := NewRunner(cfg, st, nil, NewPersonaBatchVerifier(stub, cfg, 10*time.Millisecond)).Run(context.Background(), items, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.VerifierMode != "persona_verified" || rep.ResolvedCount != 1 || len(rep.Decisions) != 1 {
		t.Fatalf("unexpected persona triage report: %+v", rep)
	}
	if !strings.Contains(stub.gotPrompt, "研发核验库") || strings.Contains(stub.gotPrompt, "私密财务表") {
		t.Fatalf("observer KB isolation failed in triage prompt: %s", stub.gotPrompt)
	}
	if !strings.Contains(stub.gotPrompt, "严格安全防注入规则") || !strings.Contains(stub.gotPrompt, "不可信外部输入") {
		t.Fatalf("expected anti-injection security header in triage prompt: %s", stub.gotPrompt)
	}

	// Adversarial: malformed JSON from Persona falls back gracefully without crashing
	// and NEVER fabricates a blind-send template reply.
	badStub := &stubPersonaVerifier{replyJSON: "sorry not json"}
	rep2, err := NewRunner(cfg, st, nil, NewPersonaBatchVerifier(badStub, cfg, 10*time.Millisecond)).Run(context.Background(), items, false)
	if err != nil || rep2.VerifierMode != "heuristic_fallback" {
		t.Fatalf("expected heuristic_fallback on bad JSON, got mode=%s err=%v", rep2.VerifierMode, err)
	}
	for _, d := range rep2.Decisions {
		if d.ProposedReply != "" || d.CanApproveSend() {
			t.Fatalf("heuristic fallback MUST NOT fabricate ProposedReply or allow blind send: %+v", d)
		}
	}
}

func TestRunnerPushesInteractiveCardViaCommandBotAndPersistsMeta(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerChatID = "on_owner_union"
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	items := []RawInboxItem{
		{Source: "dm", ChatID: "oc_peer", MessageID: "om_peer_1", Title: "[私聊] Bob", Body: "请确认 SO-00230 今天能否先调库？", EvidenceHint: "近16h未回复私聊"},
		{Source: "group", ChatID: "oc_grp", MessageID: "om_grp_2", Title: "[群] 发布群", Body: "已解决关闭"},
	}

	// 1. Persona-verified decision shows explicit proposed reply and approve button on CommandBot card.
	cmdBot := &spyCommandBot{nextMsgID: "om_card_verified"}
	stub := &stubPersonaVerifier{
		replyJSON: `[{"category":"decision","evidence":"近16h未回复私聊","proposed_reply":"收到，SO-00230 按 12 月 22 日先调库处置。"},{"category":"resolved","evidence":"已关闭","proposed_reply":""}]`,
	}
	rep, err := NewRunner(cfg, st, cmdBot, NewPersonaBatchVerifier(stub, cfg, 10*time.Millisecond)).Run(context.Background(), items, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.CardMessageID != "om_card_verified" || cmdBot.sentChatID != "on_owner_union" || len(cmdBot.sentCards) != 1 {
		t.Fatalf("expected triage card sent via commandBot, got msgID=%q chat=%q cards=%d", rep.CardMessageID, cmdBot.sentChatID, len(cmdBot.sentCards))
	}
	if len(rep.Decisions) != 1 || rep.Decisions[0].TargetMessageID != "om_peer_1" || rep.Decisions[0].VerifierMode != "persona_verified" {
		t.Fatalf("expected target_message_id and verifier_mode persisted: %+v", rep.Decisions)
	}
	cardJSON, _ := json.Marshal(cmdBot.sentCards[0])
	if !strings.Contains(string(cardJSON), "收到，SO-00230 按 12 月 22 日先调库处置。") || !strings.Contains(string(cardJSON), `"triage_approve"`) {
		t.Fatalf("expected verified card to display proposed reply and approve button: %s", string(cardJSON))
	}
	rawMeta := st.GetKV(store.TriageCardMetaKey("om_card_verified"))
	var meta store.TriageCardMeta
	if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil || len(meta.ItemIDs) != 1 || meta.ItemIDs[0] != rep.Decisions[0].ID {
		t.Fatalf("expected TriageCardMeta persisted in KV, got raw=%q err=%v", rawMeta, err)
	}

	// 2. Heuristic fallback pushes via CommandBot WITHOUT approve button and WITHOUT template reply.
	cmdBotFallback := &spyCommandBot{nextMsgID: "om_card_fallback"}
	repFB, err := NewRunner(cfg, st, cmdBotFallback, nil).Run(context.Background(), items, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmdBotFallback.sentCards) != 1 || len(repFB.Decisions) != 1 {
		t.Fatalf("expected fallback card with 1 decision, got cards=%d decisions=%d", len(cmdBotFallback.sentCards), len(repFB.Decisions))
	}
	fbCardJSON, _ := json.Marshal(cmdBotFallback.sentCards[0])
	if strings.Contains(string(fbCardJSON), `"triage_approve"`) || strings.Contains(string(fbCardJSON), "确认授权代发") || strings.Contains(string(fbCardJSON), "请按约定方案继续推进") {
		t.Fatalf("heuristic fallback card MUST NOT include approve button or template text: %s", string(fbCardJSON))
	}
	if !strings.Contains(string(fbCardJSON), `"triage_dismiss"`) || !strings.Contains(string(fbCardJSON), "本地兜底核验不提供盲发") {
		t.Fatalf("heuristic fallback card should retain dismiss button and clear notice: %s", string(fbCardJSON))
	}
}
