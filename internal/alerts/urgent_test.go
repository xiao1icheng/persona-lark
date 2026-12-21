package alerts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type fakeUrgentBot struct {
	sentCardID   string
	urgentCalls  []string
	urgentReturn string
	urgentErr    error
}

func (f *fakeUrgentBot) SendCard(context.Context, string, map[string]any) (string, error) {
	if f.sentCardID == "" {
		return "om_alert_card_1", nil
	}
	return f.sentCardID, nil
}
func (f *fakeUrgentBot) ReplyCard(context.Context, string, map[string]any, bool) (string, error) {
	return "", nil
}
func (f *fakeUrgentBot) SendText(context.Context, string, string) (string, error) { return "", nil }
func (f *fakeUrgentBot) PatchCard(context.Context, string, map[string]any) error  { return nil }
func (f *fakeUrgentBot) UrgentWithFallback(_ context.Context, _ string, _ []string, preferred string) (string, error) {
	f.urgentCalls = append(f.urgentCalls, preferred)
	if f.urgentErr != nil {
		return "", f.urgentErr
	}
	if f.urgentReturn != "" {
		return f.urgentReturn, nil
	}
	return preferred, nil
}

func TestHandleIncidentUrgentBuzzAndAutoPolicy(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dir)
	cfg.OwnerChatID = "oc_owner"
	cfg.OwnerOpenID = "ou_owner123"

	bot := &fakeUrgentBot{urgentReturn: "app"}
	res, err := HandleIncident(t.Context(), cfg, st, bot, IncidentPayload{
		Severity:   "P0",
		Title:      "核心网关延迟飙升",
		PushToLark: true,
		Urgency:    "phone",
	})
	if err != nil || !res.Pushed || res.UrgencyUsed != "app" || len(bot.urgentCalls) != 1 || bot.urgentCalls[0] != "phone" {
		t.Fatalf("unexpected P0 urgent dispatch: res=%+v err=%v calls=%v", res, err, bot.urgentCalls)
	}

	// auto urgency triggers app for P0, skips for warn
	bot2 := &fakeUrgentBot{}
	resWarn, err := HandleIncident(t.Context(), cfg, st, bot2, IncidentPayload{
		Severity:   "warn",
		Title:      "磁盘接近预警线",
		PushToLark: true,
		Urgency:    "auto",
	})
	if err != nil || resWarn.UrgencyUsed != "" || len(bot2.urgentCalls) != 0 {
		t.Fatalf("warn with auto urgency should not buzz: res=%+v calls=%v", resWarn, bot2.urgentCalls)
	}

	// Urgent error must NOT fail card delivery; records UrgencyError cleanly
	bot3 := &fakeUrgentBot{urgentErr: errors.New("rate limited")}
	resErr, err := HandleIncident(t.Context(), cfg, st, bot3, IncidentPayload{
		Severity:   "P0",
		Title:      "测试降级失败留痕",
		PushToLark: true,
		Urgency:    "app",
	})
	if err != nil || !resErr.Pushed || resErr.UrgencyError == "" {
		t.Fatalf("urgent error should preserve card push and record UrgencyError: res=%+v err=%v", resErr, err)
	}
}

func TestLarkUrgentFallbackChain(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
echo "$*" >> "` + filepath.Join(dir, "calls.log") + `"
case "$*" in
 *"urgent_phone"*) echo '{"ok":false,"error":"phone quota"}' >&2; exit 1 ;;
 *"urgent_sms"*) echo '{"ok":false,"error":"sms disabled"}' >&2; exit 1 ;;
 *"urgent_app"*) echo '{"ok":true,"data":{}}' ;;
 *) exit 2 ;;
esac`
	bin := filepath.Join(dir, "lark-cli")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cli := lark.NewCLIClient(bin, "digest")

	used, err := cli.UrgentWithFallback(t.Context(), "om_msg1", []string{"ou_owner1"}, "phone")
	if err != nil || used != "app" {
		t.Fatalf("expected phone->sms->app downgrade to succeed at app, got used=%q err=%v", used, err)
	}

	// Adversarial: invalid channel & non-ou recipient rejected before invoking CLI
	if _, err := cli.UrgentWithFallback(t.Context(), "om_msg1", []string{"ou_owner1"}, "email"); err == nil {
		t.Fatal("expected invalid channel error")
	}
	if _, err := cli.UrgentWithFallback(t.Context(), "om_msg1", []string{"bad_id"}, "app"); err == nil {
		t.Fatal("expected invalid recipient error")
	}
}
