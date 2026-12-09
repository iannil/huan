package testprop

import (
	"hash/fnv"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Gen is a deterministic pseudo-random generator for property-based tests.
type Gen struct {
	R *rand.Rand
}

// Check runs fn for `trials` randomized iterations using a deterministic seed
// derived from t.Name() (overridable via HUAN_PROP_SEED).
func Check(t *testing.T, trials int, fn func(t *testing.T, g *Gen)) {
	t.Helper()
	seed := deriveSeed(t.Name())
	if raw := os.Getenv("HUAN_PROP_SEED"); raw != "" {
		if parsed, err := strconv.ParseUint(raw, 10, 64); err == nil {
			seed = parsed
		}
	}
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	g := &Gen{R: r}
	for i := 0; i < trials; i++ {
		if t.Failed() {
			t.Logf("property failed at trial=%d seed=%d (reproduce with HUAN_PROP_SEED=%d)", i-1, seed, seed)
			return
		}
		fn(t, g)
	}
	if t.Failed() {
		t.Logf("property failed at seed=%d (reproduce with HUAN_PROP_SEED=%d)", seed, seed)
	}
}

func deriveSeed(name string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return h.Sum64()
}

func (g *Gen) Bool() bool {
	return g.R.IntN(2) == 1
}

func (g *Gen) Intn(n int) int { return g.R.IntN(n) }

func (g *Gen) Ident(n int) string { return g.FromAlphabet(asciiLower, n, n) }

func (g *Gen) IntRange(lo, hi int) int {
	if hi <= lo {
		return lo
	}
	return lo + g.R.IntN(hi-lo+1)
}

func (g *Gen) Int64Range(lo, hi int64) int64 {
	if hi <= lo {
		return lo
	}
	return lo + g.R.Int64N(hi-lo+1)
}

func (g *Gen) Float64Range(lo, hi float64) float64 {
	return lo + g.R.Float64()*(hi-lo)
}

func Pick[T any](g *Gen, items []T) T {
	return items[g.R.IntN(len(items))]
}

func (g *Gen) FromAlphabet(alphabet []rune, minLen, maxLen int) string {
	n := g.IntRange(minLen, maxLen)
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteRune(alphabet[g.R.IntN(len(alphabet))])
	}
	return b.String()
}

var (
	asciiLower = []rune("abcdefghijklmnopqrstuvwxyz0123456789")
	asciiWord  = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
	cjkRunes   = []rune("中文测试现实建构思想哲学技术架构系统设计算法证明边界条件反例回归")
	cjkPunct   = []rune("，。！？：；（）「」《》、")
	slugRunes  = []rune("abcdefghijklmnopqrstuvwxyz0123456789-")
)

func (g *Gen) ASCIIIdent(minLen, maxLen int) string {
	return g.FromAlphabet(asciiLower, minLen, maxLen)
}

func (g *Gen) Word(minLen, maxLen int) string {
	return g.FromAlphabet(asciiWord, minLen, maxLen)
}

func (g *Gen) CJK(minLen, maxLen int) string {
	return g.FromAlphabet(cjkRunes, minLen, maxLen)
}

func (g *Gen) CJKPunct() rune {
	return cjkPunct[g.R.IntN(len(cjkPunct))]
}

func (g *Gen) Slug(minLen, maxLen int) string {
	s := g.FromAlphabet(slugRunes, minLen, maxLen)
	s = strings.Trim(s, "-")
	if s == "" {
		return "p"
	}
	return s
}

func (g *Gen) MixedSentence(minWords, maxWords int) string {
	n := g.IntRange(minWords, maxWords)
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		switch g.IntRange(0, 2) {
		case 0:
			parts = append(parts, g.Word(2, 10))
		case 1:
			parts = append(parts, g.CJK(1, 6))
		default:
			parts = append(parts, g.Word(1, 5)+g.CJK(1, 3))
		}
	}
	return strings.Join(parts, " ")
}

func (g *Gen) Date() time.Time {
	year := g.IntRange(2018, 2027)
	month := time.Month(g.IntRange(1, 12))
	day := g.IntRange(1, 28)
	hour := g.IntRange(0, 23)
	min := g.IntRange(0, 59)
	return time.Date(year, month, day, hour, min, 0, 0, time.UTC)
}

func (g *Gen) Bytes(minLen, maxLen int) []byte {
	n := g.IntRange(minLen, maxLen)
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(g.R.IntN(256))
	}
	return out
}
