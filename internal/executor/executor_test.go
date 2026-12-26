// Author: xiaolicheng
package executor

import (
	"context"
	"errors"
	"testing"
)

type fakeExec struct {
	name     string
	readOnly bool
}

func (f fakeExec) Name() string               { return f.name }
func (f fakeExec) Capabilities() Capabilities { return Capabilities{SupportsReadOnlySandbox: f.readOnly} }
func (f fakeExec) Execute(_ context.Context, req Request, _ func(string)) (Result, error) {
	return Result{ProviderUsed: f.name, Output: "ok:" + req.Prompt}, nil
}

func TestRegistryEnforcesReadOnlyFailClosed(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(fakeExec{name: "safe", readOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(fakeExec{name: "unsafe", readOnly: false}); err != nil {
		t.Fatal(err)
	}
	res, err := reg.Execute(context.Background(), "safe", Request{Prompt: "hi", ReadOnly: true}, nil)
	if err != nil || res.Output != "ok:hi" {
		t.Fatalf("expected safe read-only success, got res=%+v err=%v", res, err)
	}
	if _, err := reg.Execute(context.Background(), "unsafe", Request{Prompt: "hi", ReadOnly: true}, nil); !errors.Is(err, ErrReadOnlyUnsupported) {
		t.Fatalf("expected ErrReadOnlyUnsupported, got %v", err)
	}
}
