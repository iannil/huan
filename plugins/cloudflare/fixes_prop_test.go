package main

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// Property for fix commits: c6fb530 (enforce 40MiB bucket limit in Batch()),
// 01ff6c4 (input validation), 1650d71 (concurrency limiter degrade), 7463362, 98ca09b, 816604e, d77a74f, f894c50.
func TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade(t *testing.T) {
	const maxBucketBytes = 40 * 1024 * 1024
	r := rand.New(rand.NewPCG(0xc10df1a3, 0x9e3779b9))

	for trial := 0; trial < 80; trial++ {
		n := 1 + r.IntN(40)
		assets := make([]Asset, n)
		for i := 0; i < n; i++ {
			// Generate sizes between 1 byte and 25 MiB (below CF single-file cap).
			sz := int64(1 + r.IntN(25*1024*1024))
			assets[i] = Asset{
				Path: fmt.Sprintf("/f-%d-%d.bin", trial, i),
				Hash:    fmt.Sprintf("%032x", r.Uint64()),
				Size:    sz,
			}
		}
		batches := Batch(assets)
		seen := 0
		for bi, batch := range batches {
			var sum int64
			for _, a := range batch {
				sum += a.Size
				seen++
			}
			if len(batch) > 1 && sum > maxBucketBytes {
				t.Fatalf("trial %d batch %d exceeded 40MiB limit: %d > %d (len=%d)", trial, bi, sum, maxBucketBytes, len(batch))
			}
		}
		if seen != len(assets) {
			t.Fatalf("trial %d Batch lost assets: seen=%d want=%d", trial, seen, len(assets))
		}
	}

	// Property: Limiter.Degrade is monotonic & idempotent (1650d71).
	lim := NewLimiter()
	if lim.IsDegraded() {
		t.Fatalf("new limiter must not start degraded")
	}
	for i := 0; i < 10; i++ {
		lim.Degrade()
		if !lim.IsDegraded() {
			t.Fatalf("limiter must stay degraded after Degrade()")
		}
	}
}
