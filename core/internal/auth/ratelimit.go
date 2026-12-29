package auth

import (
	"sync"
	"time"
)

// RateLimiter is a concurrency-safe in-memory sliding-window rate limiter.
type RateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	now       func() time.Time
	hits      map[string][]time.Time
	lastSweep time.Time
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 10
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{
		limit:  limit,
		window: window,
		now:    func() time.Time { return time.Now().UTC() },
		hits:   make(map[string][]time.Time),
	}
}

func (rl *RateLimiter) Allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := rl.now()
	cutoff := now.Add(-rl.window)
	rl.sweepExpiredLocked(now, cutoff)
	prev := rl.hits[key]
	kept := prev[:0]
	for _, t := range prev {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= rl.limit {
		rl.hits[key] = kept
		return false
	}
	rl.hits[key] = append(kept, now)
	return true
}

// sweepExpiredLocked 每个窗口至多扫描一次 hits，删除已完全过期的 key，
// 防止长时间运行后不同来源 key 在 map 中无限累积。
func (rl *RateLimiter) sweepExpiredLocked(now, cutoff time.Time) {
	if !rl.lastSweep.IsZero() && now.Sub(rl.lastSweep) < rl.window {
		return
	}
	for key, hits := range rl.hits {
		kept := hits[:0]
		for _, t := range hits {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(rl.hits, key)
			continue
		}
		rl.hits[key] = kept
	}
	rl.lastSweep = now
}
