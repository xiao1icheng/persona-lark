package cards

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestClipCardMarkdownRespectsByteLimitAndUTF8(t *testing.T) {
	huge := strings.Repeat("中文长输出内容测试1234567890", 3000) // > 90 KB
	clipped := ClipCardMarkdown(huge, MaxCardBytes)
	if len(clipped) > MaxCardBytes {
		t.Fatalf("exceeded byte limit: %d > %d", len(clipped), MaxCardBytes)
	}
	if !utf8.ValidString(clipped) {
		t.Fatal("clipped output broke UTF-8 boundary")
	}
	if !strings.Contains(clipped, "截断") {
		t.Fatal("expected truncation suffix")
	}
	tiny := ClipCardMarkdown("你好世界", 5)
	if len(tiny) > 5 || !utf8.ValidString(tiny) || tiny != "你" {
		t.Fatalf("tiny UTF-8 boundary broken: got %q (len=%d)", tiny, len(tiny))
	}
}

func TestDeltaCoalescerBatchingAndErrorPreservation(t *testing.T) {
	var flushed []string
	failNext := false
	c := NewDeltaCoalescer(func(chunk string) error {
		if failNext {
			return errors.New("429")
		}
		flushed = append(flushed, chunk)
		return nil
	}, 20, 200*time.Millisecond)

	now := time.Now()
	c.clock = func() time.Time { return now }

	// First delta flushes immediately
	if err := c.Add("hello"); err != nil || len(flushed) != 1 || flushed[0] != "hello" {
		t.Fatalf("first delta should flush immediately: %v %v", flushed, err)
	}
	// Rapid small deltas stay buffered
	if err := c.Add(" a"); err != nil || len(flushed) != 1 {
		t.Fatalf("small delta should buffer: %v", flushed)
	}
	if err := c.Add(" b"); err != nil || len(flushed) != 1 {
		t.Fatalf("second small delta should buffer: %v", flushed)
	}
	// Age threshold triggers coalesced flush
	now = now.Add(300 * time.Millisecond)
	if err := c.Add(" c"); err != nil || len(flushed) != 2 || flushed[1] != " a b c" {
		t.Fatalf("expected coalesced flush: %v %v", flushed, err)
	}

	// Sink error must preserve pending buffer for later retry
	failNext = true
	if err := c.Add(strings.Repeat("x", 25)); err == nil {
		t.Fatal("expected sink error")
	}
	failNext = false
	if err := c.Flush(); err != nil || len(flushed) != 3 || len(flushed[2]) != 25 {
		t.Fatalf("buffer not preserved after error: %v %v", flushed, err)
	}
}
