package release

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commit: a6cc0d2 (shell out to git for provenance, not debug.ReadBuildInfo).
func TestProp_ReleaseProvenanceSafeForArbitraryDirs(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		sub := filepath.Join(dir, g.ASCIIIdent(3, 8))
		_ = os.MkdirAll(sub, 0o755)
		if sha, _, ok := gitInfo(sub); ok || sha != "" {
			t.Fatalf("non-git dir %s should return ok=false sha=\"\", got ok=%v sha=%q", sub, ok, sha)
		}
		repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))
		sha, _, ok := gitInfo(repoRoot)
		if !ok || len(sha) < 7 {
			t.Fatalf("repo root %s should return valid git SHA, got ok=%v sha=%q", repoRoot, ok, sha)
		}
	})
}
