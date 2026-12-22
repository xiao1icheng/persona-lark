package triage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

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
	badStub := &stubPersonaVerifier{replyJSON: "sorry not json"}
	rep2, err := NewRunner(cfg, st, nil, NewPersonaBatchVerifier(badStub, cfg, 10*time.Millisecond)).Run(context.Background(), items, false)
	if err != nil || rep2.VerifierMode != "heuristic_fallback" {
		t.Fatalf("expected heuristic_fallback on bad JSON, got mode=%s err=%v", rep2.VerifierMode, err)
	}
}
