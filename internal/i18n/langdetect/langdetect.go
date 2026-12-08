// Package langdetect provides pure language-mix detection helpers.
package langdetect

import (
	"strings"
	"unicode"
)

func CountLatinWords(s string) int { return len(strings.Fields(s)) }
func CountCJKRunes(s string) (n int) {
	for _, r := range s {
		if unicode.In(r, unicode.Han) {
			n++
		}
	}
	return n
}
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
func CJKRunesOutsideCode(s string) int {
	count, inFence := 0, false
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "```") {
			inFence = !inFence
		} else if !inFence {
			count += CountCJKRunes(StripInlineCode(line))
		}
	}
	return count
}
func StripInlineCode(line string) string {
	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		ticks := 0
		for i+ticks < len(line) && line[i+ticks] == '`' {
			ticks++
		}
		delim, closeAt := line[i:i+ticks], -1
		for j := i + ticks; j+ticks <= len(line); j++ {
			if line[j:j+ticks] == delim && (j == i+ticks || line[j-1] != '`') && (j+ticks == len(line) || line[j+ticks] != '`') {
				closeAt = j
				break
			}
		}
		if closeAt < 0 {
			b.WriteString(delim)
			i += ticks
		} else {
			i = closeAt + ticks
		}
	}
	return b.String()
}
