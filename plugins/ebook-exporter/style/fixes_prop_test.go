package style

import (
	"math/rand/v2"
	"testing"
)

// Property for fix commits: c2fc397 (bounds-check ttc offset reads),
// f64fbcd (format-4 synthesis glyph offsets + cmap parse guards),
// ee04202 (cmap length guard), ef3d31f, bc93b0f.
func TestProp_SFNTAndCMapArbitraryBytesNeverPanic(t *testing.T) {
	r := rand.New(rand.NewPCG(0x5f47c1, 0xabcdef01))

	for trial := 0; trial < 300; trial++ {
		n := r.IntN(256)
		buf := make([]byte, n)
		for i := range buf {
			buf[i] = byte(r.IntN(256))
		}
		// Inject valid TTC or cmap headers half the time to stress deeper offset math.
		if n >= 12 && r.IntN(2) == 0 {
			copy(buf[:4], "ttcf")
		}
		idx := r.IntN(16) - 2
		_, _ = fontOffsetAt(buf, idx)
		_, _ = FontTrueTypeAt(buf, idx)
		_ = HasTrueTypeOutlines(buf)
		_, _ = normalizeCmap(buf)
		_, _ = parseFormat12Groups(buf)
		_, _, _ = mergeFormat12Groups(buf)
	}
}
