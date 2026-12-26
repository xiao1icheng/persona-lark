// Author: xiaolicheng
package fsatomic

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWriteFileAtomic_ConcurrentNoCollision(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "concurrent.json")
	var wg sync.WaitGroup
	errCh := make(chan error, 80)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				payload := []byte(fmt.Sprintf(`{"worker":%d,"iter":%d}`, id, i))
				if err := WriteFileAtomic(target, payload, 0o600); err != nil {
					errCh <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("unexpected concurrent WriteFileAtomic error: %v", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil || len(raw) == 0 {
		t.Fatalf("expected non-empty final file, got len=%d err=%v", len(raw), err)
	}
}

func TestWithLock_SerializesWriters(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, ".counter.lock")
	dataPath := filepath.Join(dir, "counter.txt")
	if err := os.WriteFile(dataPath, []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				err := WithLock(lockPath, true, func() error {
					b, err := os.ReadFile(dataPath)
					if err != nil {
						return err
					}
					var n int
					_, _ = fmt.Sscanf(string(b), "%d", &n)
					return WriteFileAtomic(dataPath, []byte(fmt.Sprintf("%d", n+1)), 0o600)
				})
				if err != nil {
					t.Errorf("WithLock error: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	b, err := os.ReadFile(dataPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "60" {
		t.Fatalf("expected serialized count 60, got %q", string(b))
	}
}
