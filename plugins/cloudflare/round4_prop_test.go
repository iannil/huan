package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestProp_R4_Cloudflare_LimiterDegradeStrictCapNoTokenTheft locks R4-C3:
// After Degrade() is called while normal slots are in flight, releasing normal slots
// must never steal a degraded slot token or allow > HTTPDegradedParallel post-degrade
// holders to execute concurrently.
func TestProp_R4_Cloudflare_LimiterDegradeStrictCapNoTokenTheft(t *testing.T) {
	for iter := range 20 {
		l := NewLimiter()
		ctx := context.Background()
		if err := l.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		if err := l.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		l.Degrade()

		var postActive, maxPostActive atomic.Int64
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := l.Acquire(ctx); err != nil {
					t.Errorf("iter %d acquire: %v", iter, err)
					return
				}
				cur := postActive.Add(1)
				for {
					prev := maxPostActive.Load()
					if cur <= prev || maxPostActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				postActive.Add(-1)
				l.Release()
			}()
		}
		time.Sleep(2 * time.Millisecond)
		l.Release()
		time.Sleep(time.Millisecond)
		l.Release()
		wg.Wait()

		if got := maxPostActive.Load(); got > HTTPDegradedParallel {
			t.Fatalf("iter %d: post-degrade concurrency = %d, want <= %d", iter, got, HTTPDegradedParallel)
		}
	}
}
