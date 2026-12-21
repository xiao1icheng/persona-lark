package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareSemverDescAndResolveBinary(t *testing.T) {
	if !compareSemverDesc("v22.1.0", "v20.20.2") {
		t.Fatal("expected v22.1.0 > v20.20.2")
	}
	if !compareSemverDesc("v20.20.2", "v20.9.1") {
		t.Fatal("expected v20.20.2 > v20.9.1 (numeric minor compare)")
	}
	if compareSemverDesc("v18.0.0", "v20.0.0") {
		t.Fatal("expected v18.0.0 < v20.0.0")
	}

	// Explicit path returned expanded unchanged
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "my-cli")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveBinary(fakeBin); got != fakeBin {
		t.Fatalf("explicit path mismatch: got %q want %q", got, fakeBin)
	}
	if got := EnrichedPATH(); !strings.Contains(got, "/usr/bin") {
		t.Fatalf("EnrichedPATH missing /usr/bin: %q", got)
	}
}
