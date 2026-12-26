// Author: xiaolicheng
package channel

import (
	"context"
	"testing"
)

type stubMsg struct{}

func (stubMsg) SendCard(context.Context, string, map[string]any) (string, error)        { return "m1", nil }
func (stubMsg) ReplyCard(context.Context, string, map[string]any, bool) (string, error) { return "m2", nil }
func (stubMsg) SendText(context.Context, string, string) (string, error)                { return "m3", nil }
func (stubMsg) PatchCard(context.Context, string, map[string]any) error                 { return nil }

type stubAdapter struct{ name string }

func (s stubAdapter) Name() string               { return s.name }
func (s stubAdapter) Capabilities() Capabilities { return Capabilities{InteractiveCards: true} }
func (s stubAdapter) Messenger() Messenger       { return stubMsg{} }

func TestRegistryRegisterAndLookup(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(nil); err == nil {
		t.Fatal("expected error for nil adapter")
	}
	if err := reg.Register(stubAdapter{name: "Lark"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(stubAdapter{name: "slack"}); err != nil {
		t.Fatal(err)
	}
	a, ok := reg.Get("lark")
	if !ok || a.Messenger() == nil || !a.Capabilities().InteractiveCards {
		t.Fatalf("unexpected lookup result: ok=%v", ok)
	}
	names := reg.Names()
	if len(names) != 2 || names[0] != "lark" || names[1] != "slack" {
		t.Fatalf("unexpected names: %v", names)
	}
}
