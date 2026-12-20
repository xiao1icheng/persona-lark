package leakgate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLeakGateMutationDetection(t *testing.T) {
	tmp := t.TempDir()
	cleanFile := filepath.Join(tmp, "clean.txt")
	if err := os.WriteFile(cleanFile, []byte("hello persona lark studio\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(tmp, []string{"SECRET_CORP_TOKEN"})
	if err != nil || !res.Passed {
		t.Fatalf("expected clean dir to pass, got %+v err=%v", res, err)
	}

	// Mutate: inject hardcoded home path and custom deny word
	dirtyFile := filepath.Join(tmp, "dirty.txt")
	if err := os.WriteFile(dirtyFile, []byte("path=/Users/alice/private\nref=SECRET_CORP_TOKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res2, err := Scan(tmp, []string{"SECRET_CORP_TOKEN"})
	if err != nil || res2.Passed || len(res2.Findings) < 2 {
		t.Fatalf("expected leakgate to block mutated secrets, got %+v err=%v", res2, err)
	}
}
