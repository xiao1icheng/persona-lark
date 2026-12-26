// Author: xiaolicheng
package inbox

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/lark"
)

// Verifies that slow external lark-cli network calls during DecideWithText/PrivateCard
// NEVER hold m.mu and NEVER stall concurrent Studio Snapshot()/StatusSummary() readers.
func TestOffLockIO_SlowCLIDoesNotBlockReaders(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "slow-lark-cli")
	script := `#!/bin/sh
if [ "$1" = "auth" ]; then
  echo '{"ok":true,"identities":{"user":{"openId":"ou_owner_0001","status":"valid"}}}'
  exit 0
fi
if [ "$1" = "im" ] && [ "$2" = "+chat-messages-list" ]; then
  sleep 0.35
  echo '{"ok":true,"identity":"user","data":{"messages":[{"message_id":"om_slow_1","chat_id":"oc_slow_dm","chat_type":"p2p","msg_type":"text","content":"hello","create_time":"2026-12-26 10:00","sender":{"id":"ou_peer_1","name":"Bob","sender_type":"user"}}]}}'
  exit 0
fi
if [ "$1" = "im" ] && [ "$2" = "+messages-reply" ]; then
  sleep 0.35
  echo '{"ok":true,"identity":"user","data":{"message_id":"om_replied_1"}}'
  exit 0
fi
echo '{"ok":true,"identity":"user","data":{"message_id":"om_card_1"}}'
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	msg := makeAuditPrivateMsg("om_slow_1", "oc_slow_dm", "p2p", "ou_peer_1", "Bob", "hello", "2026-12-26 10:00")
	mon := &Monitor{
		cli:   lark.NewCLIClient(fakeBin, ""),
		path:  filepath.Join(dir, "inbox.json"),
		style: openStyleStore(filepath.Join(dir, "style.json")),
		todos: openTodoStore(filepath.Join(dir, "todos.json")),
		data: state{
			Owner: "ou_owner_0001",
			Drafts: map[string]Draft{
				"om_slow_1": {
					Key:      "k_slow_1",
					Name:     "Bob",
					SenderID: "ou_peer_1",
					ChatType: "p2p",
					Chat:     "oc_slow_dm",
					Source:   "om_slow_1",
					Hash:     fingerprint(msg),
					Reply:    "收到",
					Evidence: "test",
					Created:  time.Now(),
					Status:   "pending",
				},
			},
		},
	}

	done := make(chan error, 1)
	go func() {
		_, err := mon.DecideWithText(context.Background(), "k_slow_1", "send", "", "")
		done <- err
	}()

	// Give DecideWithText time to enter the 350ms slow CLI call, then verify StatusSummary() returns in <80ms!
	time.Sleep(80 * time.Millisecond)
	start := time.Now()
	_ = mon.StatusSummary()
	_ = mon.Snapshot()
	elapsed := time.Since(start)
	if elapsed > 120*time.Millisecond {
		t.Fatalf("StatusSummary/Snapshot blocked for %v while slow CLI ran (m.mu was held across network I/O!)", elapsed)
	}

	if err := <-done; err != nil {
		t.Fatalf("DecideWithText failed: %v", err)
	}
}
