// Package langdetect provides pure language-mix detection helpers.
package langdetect

import (
	"strings"
	"unicode"
)

// CountLatinWords returns the number of whitespace-separated tokens in s.
func CountLatinWords(s string) int { return len(strings.Fields(s)) }

// CountCJKRunes returns the number of CJK Unified Ideograph (Han) runes in s.
func CountCJKRunes(s string) int {
	n := 0
	for _, r := range s {
		if unicode.In(r, unicode.Han) {
			n++
		}
	}
	return n
}

// CJKFraction returns the ratio of Han runes to total letter runes in s.
func CJKFraction(s string) float64 {
	total, cjk := 0, 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			total++
			if unicode.In(r, unicode.Han) {
				cjk++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(cjk) / float64(total)
}

// CJKRunesOutsideCode counts Han runes in s outside fenced and inline code.
func CJKRunesOutsideCode(s string) int {
	count, inFence := 0, false
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			count += CountCJKRunes(StripInlineCode(line))
		}
	}
	return count
}

// StripInlineCode removes backtick-delimited inline code spans from a single line.
func StripInlineCode(line string) string {
	var b strings.Builder
	inCode := false
	for _, r := range line {
		if r == '`' {
			inCode = !inCode
			continue
		}
		if !inCode {
			b.WriteRune(r)
		}
	}
	return b.String()
}
