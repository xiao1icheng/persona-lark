package alerts

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type spyDigestBot struct{ sent int }

func (s *spyDigestBot) SendCard(context.Context, string, map[string]any) (string, error) {
	s.sent++
	return "om_alert_1", nil
}
func (s *spyDigestBot) ReplyCard(context.Context, string, map[string]any, bool) (string, error) {
	return "", nil
}
func (s *spyDigestBot) SendText(context.Context, string, string) (string, error) { return "", nil }
func (s *spyDigestBot) PatchCard(context.Context, string, map[string]any) error  { return nil }

func TestIncidentWebhookIsolationAndPush(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerChatID = "chat_owner"
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Adversarial: pushing without DigestBot must fail closed
	if _, err := HandleIncident(context.Background(), cfg, st, nil, IncidentPayload{
		Severity: "P0", Title: "DB down", PushToLark: true,
	}); err == nil {
		t.Fatal("expected failure when DigestBot is nil and PushToLark=true")
	}

	bot := &spyDigestBot{}
	res, err := HandleIncident(context.Background(), cfg, st, bot, IncidentPayload{
		Severity: "P0", Title: "API 5xx spike", Scope: "/api/orders", PushToLark: true,
	})
	if err != nil || !res.Pushed || bot.sent != 1 {
		t.Fatalf("expected alert push via DigestBot, got res=%+v sent=%d err=%v", res, bot.sent, err)
	}
}
