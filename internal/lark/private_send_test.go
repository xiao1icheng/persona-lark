// Author: xiaolicheng
package lark

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSendTextAsUserAndReplyAsUser(t *testing.T) {
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	stdinLog := filepath.Join(dir, "stdin.log")
	respFile := filepath.Join(dir, "resp.json")
	fakeBin := filepath.Join(dir, "lark-cli")

	script := `#!/bin/sh
printf '%s\n' "$*" > "` + argsLog + `"
cat > "` + stdinLog + `"
cat "` + respFile + `"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cli := NewCLIClient(fakeBin, "cli_user_profile")

	// 1. Happy path SendTextAsUser to chat_id with idempotency key and stdin text.
	if err := os.WriteFile(respFile, []byte(`{"ok":true,"identity":"user","data":{"message_id":"om_user_sent_1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cli.SendTextAsUser(context.Background(), "oc_dm_lisi", "收到，明天处理", "triage-trg_01"); err != nil {
		t.Fatalf("SendTextAsUser failed: %v", err)
	}
	gotArgs, _ := os.ReadFile(argsLog)
	gotStdin, _ := os.ReadFile(stdinLog)
	if !strings.Contains(string(gotArgs), "--profile cli_user_profile im +messages-send --as user --chat-id oc_dm_lisi --text - --idempotency-key triage-trg_01") {
		t.Fatalf("unexpected lark-cli args: %s", string(gotArgs))
	}
	if string(gotStdin) != "收到，明天处理" {
		t.Fatalf("unexpected stdin body: %q", string(gotStdin))
	}

	// 2. Adversarial: if CLI silently downgraded to bot identity, fail closed!
	if err := os.WriteFile(respFile, []byte(`{"ok":true,"identity":"bot","data":{"message_id":"om_bot_sent"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cli.SendTextAsUser(context.Background(), "oc_dm_lisi", "test", "triage-trg_02"); err == nil {
		t.Fatal("SendTextAsUser MUST fail closed when response identity is bot")
	}

	// 3. Adversarial: union_id (on_) and empty chatID rejected before executing CLI.
	if err := cli.SendTextAsUser(context.Background(), "on_union_id", "test", "k"); err == nil {
		t.Fatal("SendTextAsUser must reject union_id")
	}
	if err := cli.SendTextAsUser(context.Background(), "", "test", "k"); err == nil {
		t.Fatal("SendTextAsUser must reject empty chatID")
	}

	// 4. ReplyAsUser passes --as user --message-id and verifies user identity.
	if err := os.WriteFile(respFile, []byte(`{"ok":true,"identity":"user","data":{"message_id":"om_user_reply_1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cli.ReplyAsUser(context.Background(), "om_orig_msg", "好的已确认", "triage-trg_03"); err != nil {
		t.Fatalf("ReplyAsUser failed: %v", err)
	}
	gotArgs, _ = os.ReadFile(argsLog)
	if !strings.Contains(string(gotArgs), "im +messages-reply --as user --message-id om_orig_msg --text - --idempotency-key triage-trg_03") {
		t.Fatalf("unexpected ReplyAsUser args: %s", string(gotArgs))
	}
}

func TestSendCardAsUserReplyCardAsUserAndMessageAppLink(t *testing.T) {
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	stdinLog := filepath.Join(dir, "stdin.log")
	respFile := filepath.Join(dir, "resp.json")
	fakeBin := filepath.Join(dir, "lark-cli")

	script := `#!/bin/sh
printf '%s\n' "$*" > "` + argsLog + `"
cat > "` + stdinLog + `"
cat "` + respFile + `"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cli := NewCLIClient(fakeBin, "cli_user_profile")
	sampleCard := map[string]any{
		"schema": "2.0",
		"header": map[string]any{"title": map[string]any{"tag": "plain_text", "content": "同步 | 排查建议"}, "template": "blue"},
		"body":   map[string]any{"elements": []map[string]any{{"tag": "markdown", "content": "ok"}}},
	}

	// 1. Happy path SendCardAsUser to user open_id.
	if err := os.WriteFile(respFile, []byte(`{"ok":true,"identity":"user","data":{"message_id":"om_card_user_1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mid, err := cli.SendCardAsUser(context.Background(), "ou_target_user", sampleCard, "comm-1")
	if err != nil || mid != "om_card_user_1" {
		t.Fatalf("SendCardAsUser failed: mid=%q err=%v", mid, err)
	}
	gotArgs, _ := os.ReadFile(argsLog)
	gotStdin, _ := os.ReadFile(stdinLog)
	if !strings.Contains(string(gotArgs), "--profile cli_user_profile im +messages-send --as user --user-id ou_target_user --msg-type interactive --content - --idempotency-key comm-1") {
		t.Fatalf("unexpected SendCardAsUser args: %s", string(gotArgs))
	}
	if !strings.Contains(string(gotStdin), `"schema":"2.0"`) {
		t.Fatalf("expected Card 2.0 JSON on stdin, got: %s", string(gotStdin))
	}

	// 2. Adversarial: silent downgrade to bot identity MUST fail closed.
	if err := os.WriteFile(respFile, []byte(`{"ok":true,"identity":"bot","data":{"message_id":"om_card_bot"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.SendCardAsUser(context.Background(), "ou_target_user", sampleCard, "comm-2"); err == nil {
		t.Fatal("SendCardAsUser MUST fail closed when response identity is bot")
	}

	// 3. Adversarial: reject union_id, malformed target ID, empty card, oversized card.
	if _, err := cli.SendCardAsUser(context.Background(), "on_union", sampleCard, "k"); err == nil {
		t.Fatal("SendCardAsUser must reject union_id")
	}
	if _, err := cli.SendCardAsUser(context.Background(), "bad_target_id", sampleCard, "k"); err == nil {
		t.Fatal("SendCardAsUser must reject non-oc_/ou_ target ID")
	}
	if _, err := cli.SendCardAsUser(context.Background(), "ou_target_user", nil, "k"); err == nil {
		t.Fatal("SendCardAsUser must reject empty card")
	}
	hugeCard := map[string]any{"schema": "2.0", "body": strings.Repeat("x", 31000)}
	if _, err := cli.SendCardAsUser(context.Background(), "ou_target_user", hugeCard, "k"); err == nil {
		t.Fatal("SendCardAsUser must reject card > 30 KB")
	}

	// 4. ReplyCardAsUser happy path + thread flag + invalid message_id guard.
	if err := os.WriteFile(respFile, []byte(`{"ok":true,"identity":"user","data":{"message_id":"om_card_reply_1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rmid, err := cli.ReplyCardAsUser(context.Background(), "om_parent_1", sampleCard, "comm-3", true)
	if err != nil || rmid != "om_card_reply_1" {
		t.Fatalf("ReplyCardAsUser failed: mid=%q err=%v", rmid, err)
	}
	gotArgs, _ = os.ReadFile(argsLog)
	if !strings.Contains(string(gotArgs), "im +messages-reply --as user --message-id om_parent_1 --msg-type interactive --content - --reply-in-thread --idempotency-key comm-3") {
		t.Fatalf("unexpected ReplyCardAsUser args: %s", string(gotArgs))
	}
	if _, err := cli.ReplyCardAsUser(context.Background(), "oc_not_msg", sampleCard, "k", false); err == nil {
		t.Fatal("ReplyCardAsUser must reject non-om_ message ID")
	}

	// 5. MessageAppLink builds standard international and domestic deep links.
	if got := MessageAppLink("oc_123", "om_456", "larksuite.com"); got != "https://applink.larksuite.com/client/message/open?openChatId=oc_123&openMessageId=om_456" {
		t.Fatalf("unexpected MessageAppLink: %s", got)
	}
	if got := MessageAppLink("", "om_456", "feishu.cn"); got != "https://applink.feishu.cn/client/message/open?openMessageId=om_456" {
		t.Fatalf("unexpected feishu MessageAppLink: %s", got)
	}
	if got := MessageAppLink("oc_123", "bad_id", "larksuite.com"); got != "" {
		t.Fatalf("invalid message_id must return empty link, got %s", got)
	}
}
