// Author: xiaolicheng
package bridge

import (
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

func TestParseRoleCommandDynamicWorkRolesAndReadOnly(t *testing.T) {
	cfg := config.Default(t.TempDir())
	dev5 := cfg.NextScaledWorkRole("dev")
	if err := cfg.UpsertWorkRole(dev5); err != nil {
		t.Fatal(err)
	}
	for _, tpl := range config.WorkRoleTemplates() {
		if tpl.ID == "qa" || tpl.ID == "dba" {
			if err := cfg.UpsertWorkRole(tpl); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Pause dev1 so /dev should route to next enabled dev role (dev2) instead of hardcoding dev1
	dev1, _ := cfg.FindWorkRole("dev1")
	dev1.Enabled = false
	if err := cfg.UpsertWorkRole(dev1); err != nil {
		t.Fatal(err)
	}

	e := &Engine{cfg: cfg}

	// 1. Custom scaled role /dev5
	spec, rest, ok := e.parseRoleCommand("/dev5 实现新接口")
	if !ok || spec.handle != "dev5" || rest != "实现新接口" || spec.readOnly {
		t.Fatalf("expected /dev5 dynamic match, got ok=%v spec=%+v rest=%q", ok, spec, rest)
	}

	// 2. Custom template @dba (readonly=true)
	spec, rest, ok = e.parseRoleCommand("@dba 检查订单表锁表风险")
	if !ok || spec.handle != "dba" || !spec.readOnly || rest != "检查订单表锁表风险" {
		t.Fatalf("expected @dba readonly match, got ok=%v spec=%+v rest=%q", ok, spec, rest)
	}

	// 3. Custom template /qa
	spec, rest, ok = e.parseRoleCommand("/qa 跑回归验证")
	if !ok || spec.handle != "qa" || rest != "跑回归验证" {
		t.Fatalf("expected /qa match, got ok=%v spec=%+v rest=%q", ok, spec, rest)
	}

	// 4. Built-in /dev skips paused dev1 and routes to next enabled dev role (dev2)
	spec, rest, ok = e.parseRoleCommand("/dev 修复列表分页")
	if !ok || spec.handle != "dev2" || rest != "修复列表分页" {
		t.Fatalf("expected /dev to pick enabled dev2 after dev1 paused, got ok=%v spec=%+v", ok, spec)
	}

	// 5. Adversarial: paused role /dev1 does NOT match directly
	if _, _, ok := e.parseRoleCommand("/dev1 这条不应命中停用角色"); ok {
		t.Fatal("expected paused role /dev1 not to match")
	}

	// 6. Adversarial: unknown slash command must not hijack regular commands
	if _, _, ok := e.parseRoleCommand("/unknowncmd hello"); ok {
		t.Fatal("expected unknown slash command to return false")
	}
}
