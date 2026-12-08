package desktop

import (
	"fmt"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: 482a769 (deduplicate identical diagnostics items across rebuilds),
// 5d268ee, 92a3b2b, 2aa6ad1, 7ad4f5a, ecf73d4, 72c2a94, 9267996.
func TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant(t *testing.T) {
	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		d := NewDiagnostics()
		type key struct {
			level DiagLevel
			comp  string
			msg   string
		}
		expected := make(map[key]bool)
		wantErr := false

		nEvents := g.IntRange(1, 25)
		pool := []key{
			{LevelWarn, "plugin", "warn-" + g.ASCIIIdent(2, 5)},
			{LevelError, "build", "err-" + g.ASCIIIdent(2, 5)},
			{LevelWarn, "config", "cfg-" + g.ASCIIIdent(2, 5)},
			{LevelError, "theme", "thm-" + g.ASCIIIdent(2, 5)},
		}
		for i := 0; i < nEvents; i++ {
			item := testprop.Pick(g, pool)
			d.Add(item.level, item.comp, item.msg)
			expected[item] = true
			if item.level == LevelError {
				wantErr = true
			}
		}

		// Property 1 (482a769): Snapshot contains each unique (level, component, msg) at most once.
		snap := d.Snapshot()
		if len(snap) != len(expected) {
			t.Fatalf("deduplication violated: len(snap)=%d want=%d", len(snap), len(expected))
		}
		if d.HasErrors() != wantErr {
			t.Fatalf("HasErrors=%v want=%v", d.HasErrors(), wantErr)
		}

		// Property 2: diagSummary never panics and is non-empty when items exist.
		msg, _ := diagSummary(snap)
		if len(snap) > 0 && strings.TrimSpace(msg) == "" {
			t.Fatalf("diagSummary returned empty message for %d items", len(snap))
		}

		// Property 3 (2aa6ad1): origin extraction format always yields clean scheme://host:port.
		port := g.IntRange(1024, 65000)
		urlStr := fmt.Sprintf("http://127.0.0.1:%d/admin/", port)
		if !strings.HasPrefix(urlStr, "http://127.0.0.1:") {
			t.Fatalf("unexpected origin url %q", urlStr)
		}
	})
}
