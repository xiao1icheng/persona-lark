// Author: xiaolicheng
package store

import (
	"path/filepath"
	"testing"
)

func TestOpenRepository_DefaultJSONWALAndCustomDriver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	repo, err := OpenRepository("", path)
	if err != nil {
		t.Fatalf("OpenRepository default failed: %v", err)
	}
	if err := repo.SetKV("k1", "v1"); err != nil {
		t.Fatal(err)
	}
	if got := repo.GetKV("k1"); got != "v1" {
		t.Fatalf("expected v1, got %q", got)
	}
	if _, err := OpenRepository("nonexistent_driver", path); err == nil {
		t.Fatalf("expected unknown driver error")
	}
	if err := RegisterDriver("custom-test", func(p string) (Repository, error) { return Open(p) }); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRepository("custom-test", path); err != nil {
		t.Fatalf("custom driver open failed: %v", err)
	}
}
