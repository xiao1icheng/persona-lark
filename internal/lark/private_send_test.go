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
