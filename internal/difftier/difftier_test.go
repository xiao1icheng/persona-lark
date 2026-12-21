package difftier

import (
	"testing"
)

func TestClassifyDeterministicTiers(t *testing.T) {
	// Tier S: pure docs
	rDoc := Classify([]FileStat{{Path: "README.md", Additions: 20, Deletions: 5}}, "")
	if rDoc.Tier != TierS {
		t.Fatalf("expected TierS for pure docs, got %+v", rDoc)
	}

	// Tier S: tiny isolated non-contract change
	rSmall := Classify([]FileStat{{Path: "internal/ui/label.go", Additions: 12, Deletions: 4}}, "const label = 'ok'")
	if rSmall.Tier != TierS {
		t.Fatalf("expected TierS for tiny isolated change, got %+v", rSmall)
	}

	// Tier M: touches route/controller or medium size
	rMed := Classify([]FileStat{{Path: "internal/web/user_controller.go", Additions: 45, Deletions: 10}}, "func handleUser() {}")
	if rMed.Tier != TierM {
		t.Fatalf("expected TierM for controller contract change, got %+v", rMed)
	}

	// Tier L: money/wallet/SQL/auth path
	rMoney := Classify([]FileStat{{Path: "internal/wallet/ledger_service.go", Additions: 5, Deletions: 2}}, "")
	if rMoney.Tier != TierL || len(rMoney.HighRiskPaths) != 1 {
		t.Fatalf("expected TierL for wallet path, got %+v", rMoney)
	}

	// Tier L: SQL file
	rSQL := Classify([]FileStat{{Path: "sql/20261221_add_col.sql", Additions: 3, Deletions: 0}}, "")
	if rSQL.Tier != TierL {
		t.Fatalf("expected TierL for .sql file, got %+v", rSQL)
	}

	// Tier L: high-risk diff keyword even in ordinary filename
	rKw := Classify([]FileStat{{Path: "internal/job/cleanup.go", Additions: 5, Deletions: 0}}, "db.Exec(\"ALTER TABLE orders ADD COLUMN x\")")
	if rKw.Tier != TierL {
		t.Fatalf("expected TierL for ALTER TABLE diff keyword, got %+v", rKw)
	}

	// Tier L: large change > 400 lines
	rLarge := Classify([]FileStat{{Path: "internal/foo/bar.go", Additions: 300, Deletions: 150}}, "")
	if rLarge.Tier != TierL {
		t.Fatalf("expected TierL for >400 lines, got %+v", rLarge)
	}
}

func TestClassifyGitRepoRejectsUnsafeRefs(t *testing.T) {
	if _, err := ClassifyGitRepo(t.Context(), ".", "--output=/tmp/evil", ""); err == nil {
		t.Fatal("expected flag-like baseRef rejected")
	}
	if _, err := ClassifyGitRepo(t.Context(), ".", "main", "; rm -rf /"); err == nil {
		t.Fatal("expected shell metachar headRef rejected")
	}
}
