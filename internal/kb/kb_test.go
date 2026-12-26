// Author: xiaolicheng
package kb

import (
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

func TestNormalizeToggleAndFilterForRole(t *testing.T) {
	src, err := AddFromURL("7123456789012345678", "研发知识库", []string{"main", "invalid_role"})
	if err != nil {
		t.Fatalf("AddFromURL failed: %v", err)
	}
	if src.Type != "wiki_space" || src.Token != "7123456789012345678" {
		t.Fatalf("unexpected source: %+v", src)
	}
	if len(src.Roles) != 1 || src.Roles[0] != "main" {
		t.Fatalf("expected invalid role stripped, got %v", src.Roles)
	}

	list := Normalize([]config.KnowledgeSource{
		src,
		{ID: src.ID, Title: "duplicate should be dropped", Enabled: true},
		{ID: "kb_disabled", Title: "Disabled", Type: "local_md", Roles: []string{"main"}, Enabled: false},
	})
	if len(list) != 2 {
		t.Fatalf("expected deduped len=2, got %d", len(list))
	}

	list, err = ToggleRole(list, src.ID, "worker")
	if err != nil {
		t.Fatalf("ToggleRole add failed: %v", err)
	}
	if len(FilterForRole(list, "worker")) != 1 {
		t.Fatalf("expected worker to see enabled source")
	}
	if len(FilterForRole(list, "observer")) != 0 {
		t.Fatalf("expected observer blocked")
	}
	if _, err := ToggleRole(list, src.ID, "bogus"); err == nil {
		t.Fatalf("expected invalid role error")
	}
}
