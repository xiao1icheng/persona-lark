package inbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
)

// LocalTodo stores a fallback personal todo item when Lark Task OAuth scope is unavailable.
type LocalTodo struct {
	ID          string    `json:"id"`
	SourceID    string    `json:"source_id,omitempty"`
	Summary     string    `json:"summary"`
	Description string    `json:"description,omitempty"`
	Due         string    `json:"due,omitempty"`
	Completed   bool      `json:"completed"`
	CreatedAt   time.Time `json:"created_at"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
}

// UnifiedTodo normalizes both Lark Tasks and local fallback todos for cards and Studio UI.
type UnifiedTodo struct {
	ID        string `json:"id"`
	Summary   string `json:"summary"`
	Source    string `json:"source"` // "lark" | "local"
	Due       string `json:"due,omitempty"`
	URL       string `json:"url,omitempty"`
	Completed bool   `json:"completed"`
}

type todoFile struct {
	Version int         `json:"version"`
	Items   []LocalTodo `json:"items"`
}

type todoStore struct {
	mu   sync.Mutex
	path string
	data todoFile
}

func openTodoStore(path string) *todoStore {
	s := &todoStore{
		path: path,
		data: todoFile{Version: 1},
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	var loaded todoFile
	if json.Unmarshal(b, &loaded) != nil {
		log.Print("本地待办文件损坏，已重置为空列表")
		return s
	}
	if loaded.Version == 0 {
		loaded.Version = 1
	}
	s.data = loaded
	return s
}

func (s *todoStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".todos-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Add inserts a local todo (idempotent by sourceID when non-empty).
func (s *todoStore) Add(sourceID, summary, description, due string) (LocalTodo, error) {
	if s == nil {
		return LocalTodo{}, errors.New("待办存储不可用")
	}
	summary = strings.TrimSpace(redact.Text(summary))
	if summary == "" {
		return LocalTodo{}, errors.New("待办标题不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sourceID != "" {
		for _, it := range s.data.Items {
			if it.SourceID == sourceID {
				return it, nil
			}
		}
	}
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	item := LocalTodo{
		ID:          "td_" + hex.EncodeToString(buf),
		SourceID:    sourceID,
		Summary:     clipRunes(summary, 100),
		Description: clipRunes(strings.TrimSpace(redact.Text(description)), 400),
		Due:         strings.TrimSpace(due),
		CreatedAt:   time.Now().UTC(),
	}
	s.data.Items = append([]LocalTodo{item}, s.data.Items...)
	if len(s.data.Items) > 200 {
		s.data.Items = s.data.Items[:200]
	}
	if err := s.saveLocked(); err != nil {
		return LocalTodo{}, err
	}
	return item, nil
}

// ListOpen returns incomplete local todos newest first.
func (s *todoStore) ListOpen() []LocalTodo {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []LocalTodo
	for _, it := range s.data.Items {
		if !it.Completed {
			out = append(out, it)
		}
	}
	slices.SortFunc(out, func(a, b LocalTodo) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out
}

// Complete marks a local todo done.
func (s *todoStore) Complete(id string) error {
	if s == nil || strings.TrimSpace(id) == "" {
		return errors.New("未找到对应待办")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, it := range s.data.Items {
		if it.ID == id {
			if it.Completed {
				return nil
			}
			s.data.Items[i].Completed = true
			s.data.Items[i].CompletedAt = time.Now().UTC()
			return s.saveLocked()
		}
	}
	return errors.New("未找到对应待办")
}

// ListUnifiedTodos combines live Lark Tasks (when scope is granted) with local fallback todos.
func ListUnifiedTodos(ctx context.Context, cli *lark.CLIClient, local *todoStore) (items []UnifiedTodo, note string) {
	if cli != nil {
		larkTasks, err := cli.ListMyTasks(ctx, 20)
		if err == nil {
			for _, t := range larkTasks {
				items = append(items, UnifiedTodo{
					ID:      t.ID,
					Summary: t.Summary,
					Source:  "lark",
					Due:     t.Due,
					URL:     t.URL,
				})
			}
		} else if lark.IsMissingScopeError(err) {
			note = "提示：飞书任务尚未授权 `task:task:read`，当前展示本机待办清单。"
		}
	}
	if local != nil {
		for _, lt := range local.ListOpen() {
			items = append(items, UnifiedTodo{
				ID:      lt.ID,
				Summary: lt.Summary,
				Source:  "local",
				Due:     lt.Due,
			})
		}
	}
	return items, note
}

func clipRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}
