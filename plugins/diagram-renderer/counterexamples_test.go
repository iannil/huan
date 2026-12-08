package main

import (
	"strings"
	"testing"
)

// Regression for DR-2: highlightDivRe never spans across closing </div> into unrelated prose.
func TestRegression_DR2_DiagramRendererPreservesInterveningProse(t *testing.T) {
	htmlSrc := `<div class="highlight"><pre><code>plain</code></pre></div>` +
		`<p>Important prose</p>` +
		`<div class="highlight"><pre><code class="language-mermaid" data-lang="mermaid">graph TD; A--&gt;B</code></pre></div>`
	blocks := findDiagramBlocks(htmlSrc, []string{"mermaid"})
	if len(blocks) != 1 {
		t.Fatalf("expected 1 diagram block, got %d", len(blocks))
	}
	if strings.Contains(blocks[0].Full, "<p>Important prose</p>") {
		t.Fatalf("diagram block match swallowed unrelated prose: %q", blocks[0].Full)
	}
}
