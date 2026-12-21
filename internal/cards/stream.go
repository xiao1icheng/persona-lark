package cards

import (
	"sync"
	"time"
	"unicode/utf8"
)

// MaxCardBytes stays safely under Lark Card 2.0's 30 KB payload limit.
const MaxCardBytes = 28000

// ClipCardMarkdown trims a UTF-8 markdown string so its encoded size stays within maxBytes.
func ClipCardMarkdown(s string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxCardBytes
	}
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "\n\n…（内容较长已按 Card 2.0 安全字节上限截断）"
	budget := maxBytes - len(suffix)
	if budget <= 0 {
		cut := maxBytes
		for cut > 0 && !utf8.ValidString(s[:cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := budget
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut] + suffix
}

// DeltaCoalescer batches rapid streaming card updates into fewer PatchCard calls
// to avoid Lark rate limits while flushing the very first delta immediately for crisp UX.
type DeltaCoalescer struct {
	mu       sync.Mutex
	sink     func(chunk string) error
	maxChars int
	maxAge   time.Duration
	clock    func() time.Time

	pending    string
	firstAt    time.Time
	flushedAny bool
}

// NewDeltaCoalescer constructs a coalescer with safe defaults (512 runes / 250ms).
func NewDeltaCoalescer(sink func(chunk string) error, maxChars int, maxAge time.Duration) *DeltaCoalescer {
	if maxChars <= 0 {
		maxChars = 512
	}
	if maxAge <= 0 {
		maxAge = 250 * time.Millisecond
	}
	return &DeltaCoalescer{
		sink:     sink,
		maxChars: maxChars,
		maxAge:   maxAge,
		clock:    time.Now,
	}
}

// Add appends streaming text and flushes immediately on first chunk, size threshold, or age threshold.
func (c *DeltaCoalescer) Add(delta string) error {
	if delta == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if c.pending == "" {
		c.firstAt = now
	}
	c.pending += delta
	if !c.flushedAny || utf8.RuneCountInString(c.pending) >= c.maxChars || now.Sub(c.firstAt) >= c.maxAge {
		return c.flushLocked()
	}
	return nil
}

// Flush pushes any buffered text to the sink. If the sink fails, the buffer is preserved for retry.
func (c *DeltaCoalescer) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flushLocked()
}

func (c *DeltaCoalescer) flushLocked() error {
	if c.pending == "" || c.sink == nil {
		return nil
	}
	if err := c.sink(c.pending); err != nil {
		return err
	}
	c.pending = ""
	c.firstAt = time.Time{}
	c.flushedAny = true
	return nil
}
