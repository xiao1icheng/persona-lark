// Author: xiaolicheng
package executor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrReadOnlyUnsupported is returned fail-closed when a caller requests read-only execution
// on an executor that does not enforce a read-only sandbox.
var ErrReadOnlyUnsupported = errors.New("executor does not support read-only sandbox")

// Capabilities declares an execution provider's safety and streaming guarantees.
type Capabilities struct {
	SupportsReadOnlySandbox bool `json:"supports_read_only_sandbox"`
	SupportsStreaming       bool `json:"supports_streaming"`
	SupportsMultiAccount    bool `json:"supports_multi_account"`
}

// Request is the normalized provider-agnostic execution request.
type Request struct {
	Prompt    string
	CWD       string
	ReadOnly  bool
	Providers []string
	Timeout   time.Duration
}

// Result is the normalized provider-agnostic execution result.
type Result struct {
	ProviderUsed string
	AccountUsed  string
	FallbackUsed bool
	Output       string
	DurationMS   int64
}

// Executor is the stable plugin contract for coding/reasoning backends
// (Persona Hub, standalone Codex/AGY/Claude/GLM, or future custom runners).
type Executor interface {
	Name() string
	Capabilities() Capabilities
	Execute(ctx context.Context, req Request, onChunk func(string)) (Result, error)
}

// Registry manages named Executor plugins and enforces fail-closed ReadOnly capability gating.
type Registry struct {
	mu        sync.RWMutex
	executors map[string]Executor
}

// NewRegistry creates an empty Executor registry.
func NewRegistry() *Registry {
	return &Registry{executors: map[string]Executor{}}
}

// Register registers an Executor by its normalized lowercase name.
func (r *Registry) Register(ex Executor) error {
	if ex == nil {
		return errors.New("executor is nil")
	}
	name := strings.ToLower(strings.TrimSpace(ex.Name()))
	if name == "" {
		return errors.New("executor name is empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.executors == nil {
		r.executors = map[string]Executor{}
	}
	r.executors[name] = ex
	return nil
}

// Get retrieves a registered Executor by name.
func (r *Registry) Get(name string) (Executor, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	ex, ok := r.executors[key]
	return ex, ok
}

// Names returns all registered executor names in sorted order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.executors))
	for k := range r.executors {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Execute dispatches req to the named executor while enforcing fail-closed ReadOnly capability checks.
func (r *Registry) Execute(ctx context.Context, name string, req Request, onChunk func(string)) (Result, error) {
	ex, ok := r.Get(name)
	if !ok {
		return Result{}, fmt.Errorf("executor %q not registered", name)
	}
	if req.ReadOnly && !ex.Capabilities().SupportsReadOnlySandbox {
		return Result{}, fmt.Errorf("%w: %s", ErrReadOnlyUnsupported, ex.Name())
	}
	return ex.Execute(ctx, req, onChunk)
}
