package secrets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptedVaultNoPlaintextOnDisk(t *testing.T) {
	tmp := t.TempDir()
	v, err := New(tmp, false)
	if err != nil {
		t.Fatal(err)
	}
	secretVal := "top-secret-app-token-998877"
	if err := v.Set("command_bot_secret", secretVal); err != nil {
		t.Fatal(err)
	}
	got, err := v.Get("command_bot_secret")
	if err != nil || got != secretVal {
		t.Fatalf("vault roundtrip failed: got=%q err=%v", got, err)
	}
	for _, fn := range []string{"vault.enc", "vault.index.json"} {
		b, err := os.ReadFile(filepath.Join(tmp, fn))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), secretVal) {
			t.Fatalf("plaintext secret found in %s", fn)
		}
	}
	st := v.Status([]string{"command_bot_secret"})
	if len(st) != 1 || !st[0].Configured || strings.Contains(st[0].Preview, "top-secret") {
		t.Fatalf("unexpected masked status: %+v", st)
	}
}
