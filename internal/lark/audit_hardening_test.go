// Author: xiaolicheng
package lark

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAudit_MediaStageDirTraversalBlocked_And_PatchCardEscaped(t *testing.T) {
	stage := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if isWithinStageDir(stage, outsideFile) {
		t.Fatalf("expected outside path rejected by isWithinStageDir")
	}
	if isWithinStageDir(stage, filepath.Join(stage, "..", filepath.Base(outside), "secret.txt")) {
		t.Fatalf("expected .. traversal path rejected by isWithinStageDir")
	}
	insideFile := filepath.Join(stage, "ok.png")
	if err := os.WriteFile(insideFile, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isWithinStageDir(stage, insideFile) {
		t.Fatalf("expected valid file inside stageDir accepted")
	}

	// copyMgetResources must ignore resources pointing outside stageDir.
	dest := t.TempDir()
	res := map[string]any{
		"data": map[string]any{
			"messages": []any{
				map[string]any{
					"resources": []any{
						map[string]any{"local_path": outsideFile},
						map[string]any{"local_path": insideFile},
					},
				},
			},
		},
	}
	saved := copyMgetResources(res, stage, dest)
	if len(saved) != 1 || filepath.Base(saved[0]) != "ok.png" {
		t.Fatalf("expected only insideFile copied, got %v", saved)
	}

	// PatchCard must reject path injection message IDs.
	cli := NewCLIClient("lark-cli", "")
	if err := cli.PatchCard(context.Background(), "om_123/../../evil", map[string]any{"a": 1}); err == nil {
		t.Fatalf("expected PatchCard to reject path-injection messageID")
	}
}
