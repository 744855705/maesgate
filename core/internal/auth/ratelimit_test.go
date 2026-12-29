package auth

import (
	"testing"
	"time"
)

func TestRateLimiterSweepsExpiredKeys(t *testing.T) {
	rl := NewRateLimiter(2, time.Minute)
	base := time.Now().UTC()
	rl.now = func() time.Time { return base }
	for _, key := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		if !rl.Allow(key) {
			t.Fatalf("Allow(%q) at base time = false, want true", key)
		}
	}
	if got := len(rl.hits); got != 3 {
		t.Fatalf("len(hits) = %d, want 3", got)
	}

	base = base.Add(2 * time.Minute)
	if !rl.Allow("10.0.0.4") {
		t.Fatalf("Allow after window expiry = false, want true")
	}
	if got := len(rl.hits); got != 1 {
		t.Fatalf("len(hits) after sweep = %d, want 1 (expired keys must be deleted)", got)
	}
	if _, ok := rl.hits["10.0.0.4"]; !ok {
		t.Fatalf("active key 10.0.0.4 missing after sweep")
	}
}
