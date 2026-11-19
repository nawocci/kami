package main

import (
	"sync"
	"time"
)

// limiter is a per-key token bucket. Keys are "kind:ip" so reads and writes
// get independent budgets. Stale buckets are swept so the map cannot grow
// without bound under a distributed scan.
type limiter struct {
	mu     sync.Mutex
	m      map[string]*bucket
	rate   float64 // tokens added per second
	burst  float64 // bucket capacity
	lastGC time.Time
}

type bucket struct {
	tokens float64
	seen   time.Time
}

func newLimiter(rate, burst float64) *limiter {
	if rate <= 0 {
		rate = 1
	}
	if burst < 1 {
		burst = 1
	}
	return &limiter{
		m:      make(map[string]*bucket),
		rate:   rate,
		burst:  burst,
		lastGC: time.Now(),
	}
}

func (l *limiter) allow(key string) bool {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastGC) > time.Minute {
		l.gcLocked(now)
		l.lastGC = now
	}

	b, ok := l.m[key]
	if !ok {
		l.m[key] = &bucket{tokens: l.burst - 1, seen: now}
		return true
	}
	b.tokens += now.Sub(b.seen).Seconds() * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.seen = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (l *limiter) gcLocked(now time.Time) {
	idle := time.Duration(l.burst/l.rate)*time.Second + time.Minute
	for k, b := range l.m {
		if now.Sub(b.seen) > idle {
			delete(l.m, k)
		}
	}
}
