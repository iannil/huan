package main

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/iannil/huan-plugin-ebook-exporter/content"
)

// Property for fix commits: bf89c70 (empty EN title falls back to ZH title in fileStem),
// 351d880 (format-scoped manifest keys), d534215 (kind-scoped manifest keys).
func TestProp_EbookFileStemFallbackAndDistinctLangStems(t *testing.T) {
	r := rand.New(rand.NewPCG(0xeb00c1, 0x1234567))
	zhWords := []string{"现实建构", "哲学导论", "技术架构", "系统设计", "实践手册"}

	for trial := 0; trial < 80; trial++ {
		zhTitle := fmt.Sprintf("%s-%d", zhWords[r.IntN(len(zhWords))], trial)
		u := &unit{
			baseName: fmt.Sprintf("book-%d", trial),
			agg: &content.BookEntry{
				TitleZH: zhTitle,
				TitleEN: "", // empty EN title must fall back to ZH + "-en"
			},
		}
		stemEN := fileStem(u, content.LangEN)
		stemZH := fileStem(u, content.LangZH)
		if stemEN == "" || !strings.Contains(stemEN, sanitizeFilename(zhTitle)) {
			t.Fatalf("trial %d: empty EN title failed to fall back to ZH title %q: got %q (zh=%q)", trial, zhTitle, stemEN, stemZH)
		}
		if stemEN == stemZH {
			t.Fatalf("trial %d: EN and ZH stems collided: %q", trial, stemEN)
		}
		if strings.ContainsAny(stemEN, `/\`) {
			t.Fatalf("trial %d: fileStem contains path separator: %q", trial, stemEN)
		}
	}
}
