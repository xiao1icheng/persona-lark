// Author: xiaolicheng
package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestApprovalCountsAtomicAndRollback(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	a, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	const n = 32
	for i := range n {
		wg.Go(func() {
			s := []*Store{a, b}[i%2]
			id := fmt.Sprint(i)
			value := map[string]any{"items": map[string]any{id: map[string]string{"degrade_reason": "machine_conflict"}}}
			if err := s.MutateApprovalsFenced("approvals", 0, "", func(string) (any, map[string]string, error) {
				return value, map[string]string{id: "machine_conflict"}, nil
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var counts map[string]int
	if _, err := a.GetJSON(ApprovalDegradeCounts, &counts); err != nil || counts["machine_conflict"] != n {
		t.Fatal(counts, err)
	}
	// A valid file name and lock, but the temporary suffix exceeds NAME_MAX at flush.
	s, err := Open(filepath.Join(t.TempDir(), strings.Repeat("s", 245)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MutateApprovalsFenced("approvals", 0, "", func(string) (any, map[string]string, error) { return "invalid", map[string]string{"x": "x"}, nil }); err == nil {
		t.Fatal("flush unexpectedly succeeded")
	}
	if s.GetKV("approvals") != "" || s.GetKV(ApprovalDegradeCounts) != "" || s.data.Revision != 0 {
		t.Fatal("failed mutation leaked into memory")
	}
}
