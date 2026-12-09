package main

import (
	"context"
	"sync"
)

// HTTPMaxParallel is the hard cap on concurrent in-flight HTTP POST requests
// to Cloudflare (Pages assets/upload + R2 PutObject). Per ADR 0002 §14.3 this
// is not user-tunable — exceeding 3 typically trips CF gateway 5xx.
const HTTPMaxParallel = 3

// HTTPDegradedParallel is the cap after a gateway 5xx triggers auto-degrade
// per ADR 0002 §9. Degrade is one-way (this constant never grows back during
// a single deploy invocation).
const HTTPDegradedParallel = 1

// Limiter caps concurrent HTTP requests per ADR §14.3 (3 normal, 1 degraded).
// Safe for concurrent use; post-Degrade acquires strictly enforce HTTPDegradedParallel.
type Limiter struct {
	mu       sync.Mutex
	inFlight int
	degraded bool
	waitCh   chan struct{}
}

// NewLimiter returns a fresh Limiter in non-degraded state.
func NewLimiter() *Limiter {
	return &Limiter{waitCh: make(chan struct{})}
}

func (l *Limiter) limitLocked() int {
	if l.degraded {
		return HTTPDegradedParallel
	}
	return HTTPMaxParallel
}

// Acquire blocks until a slot is available or ctx is cancelled. Callers MUST
// call Release when done with the slot.
func (l *Limiter) Acquire(ctx context.Context) error {
	for {
		l.mu.Lock()
		if l.inFlight < l.limitLocked() {
			l.inFlight++
			l.mu.Unlock()
			return nil
		}
		ch := l.waitCh
		l.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Release frees one slot. Must be called exactly once per successful Acquire.
func (l *Limiter) Release() {
	l.mu.Lock()
	if l.inFlight > 0 {
		l.inFlight--
	}
	close(l.waitCh)
	l.waitCh = make(chan struct{})
	l.mu.Unlock()
}

// Degrade permanently lowers the concurrency cap to HTTPDegradedParallel.
func (l *Limiter) Degrade() {
	l.mu.Lock()
	l.degraded = true
	l.mu.Unlock()
}

// IsDegraded returns whether Degrade has been called.
func (l *Limiter) IsDegraded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.degraded
}
