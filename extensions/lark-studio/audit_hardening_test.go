// Author: xiaolicheng
package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Regression for AV-16: empty ~/.persona-lark directory must NOT shadow ~/.persona-lark-studio/config.json.
func TestAuditAV16_ResolveHome_EmptyCanonicalDoesNotShadowLegacy(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("PERSONA_LARK_HOME", "")
	t.Setenv("PERSONA_LARK_STUDIO_HOME", "")

	legacyDir := filepath.Join(fakeHome, ".persona-lark-studio")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "config.json"), []byte(`{"persona_url":"http://127.0.0.1:18660"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	canonicalDir := filepath.Join(fakeHome, ".persona-lark")
	if err := os.MkdirAll(canonicalDir, 0o700); err != nil {
		t.Fatal(err)
	}

	a := &app{}
	got := a.resolveHome()
	_, _, _, configured := a.loadData()
	if got != legacyDir || !configured {
		t.Fatalf("expected legacyDir %q with configured=true, got %q configured=%v", legacyDir, got, configured)
	}
}
