// Author: xiaolicheng
package lark

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCardTransportHardLimit(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-cli")
	log := filepath.Join(dir, "attempts")
	t.Setenv("CALLS", log)
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
echo called >> "$CALLS"
cat >/dev/null
echo '{"ok":true,"identity":"user","data":{"message_id":"om_card"}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	cli := NewCLIClient(bin, "test")
	ctx := t.Context()
	card := map[string]any{"t": strings.Repeat("x", 27992)}
	raw, err := json.Marshal(card)
	if err != nil || len(raw) != 28000 {
		t.Fatal(len(raw), err)
	}
	if _, err = cli.SendCard(ctx, "oc_dm", card); err != nil {
		t.Fatal(err)
	}
	if err = cli.PatchCard(ctx, "om_card", card); err != nil {
		t.Fatal(err)
	}
	card["t"] = strings.Repeat("界", 9331)
	if raw, err = json.Marshal(card); err != nil || len(raw) != 28001 {
		t.Fatal(len(raw), err)
	}
	_, send := cli.SendCard(ctx, "oc_dm", card)
	_, union := cli.SendCard(ctx, "on_user", card)
	_, reply := cli.ReplyCard(ctx, "om_card", card, false)
	_, private := cli.PrivateCard(ctx, "ou_owner", "key", card)
	_, user := cli.SendCardAsUser(ctx, "oc_dm", card, "key")
	_, thread := cli.ReplyCardAsUser(ctx, "om_card", card, "key", true)
	for i, err := range []error{send, union, reply, private, user, thread, cli.PatchCard(ctx, "om_card", card)} {
		if err == nil {
			t.Errorf("oversize accepted: %d", i)
		}
	}
	got, err := os.ReadFile(log)
	if err != nil || strings.Count(string(got), "called") != 2 {
		t.Fatalf("unexpected CLI calls %q %v", got, err)
	}
}
