package usecase

import (
	"sync"
	"time"
)

// rateLimiter is a per-key sliding-window counter. It bounds how many
// mention-triggered jobs one author can start per repo per window — every
// mention costs a Crush run, so unbounded mentions are unbounded spend.
type rateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string][]time.Time
	lastGC time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, hits: make(map[string][]time.Time)}
}

// allow reports whether the key may consume another slot and records the hit
// when it may. A limit of 0 disables limiting.
func (l *rateLimiter) allow(key string, now time.Time) bool {
	ok, _ := l.allowWithRetryAfter(key, now)
	return ok
}

// allowWithRetryAfter reports whether the key may proceed, plus the actual
// duration until the oldest hit in the active window expires when rejected.
func (l *rateLimiter) allowWithRetryAfter(key string, now time.Time) (bool, time.Duration) {
	if l == nil || l.limit <= 0 {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastGC) > l.window {
		for k, ts := range l.hits {
			if kept := prune(ts, now, l.window); len(kept) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = kept
			}
		}
		l.lastGC = now
	}

	ts := prune(l.hits[key], now, l.window)
	if len(ts) >= l.limit {
		l.hits[key] = ts
		retryAfter := max(time.Duration(0), ts[0].Add(l.window).Sub(now))
		return false, retryAfter
	}
	l.hits[key] = append(ts, now)
	return true, 0
}

// feedbackDeduper prevents operational feedback replies (rate-limit, duplicate,
// draft, closed, etc.) from amplifying GitHub comment/notification traffic.
type feedbackDeduper struct {
	mu     sync.Mutex
	window time.Duration
	max    int
	seen   map[string]time.Time
}

func newFeedbackDeduper(window time.Duration, maxEntries int) *feedbackDeduper {
	if window <= 0 {
		window = 5 * time.Minute
	}
	if maxEntries <= 0 {
		maxEntries = 2000
	}
	return &feedbackDeduper{window: window, max: maxEntries, seen: make(map[string]time.Time)}
}

func (f *feedbackDeduper) allow(key string, now time.Time) bool {
	if f == nil {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) >= f.max {
		for k, t := range f.seen {
			if now.Sub(t) >= f.window {
				delete(f.seen, k)
			}
		}
		if len(f.seen) >= f.max {
			return false
		}
	}
	if t, ok := f.seen[key]; ok && now.Sub(t) < f.window {
		return false
	}
	f.seen[key] = now
	return true
}

func prune(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	cutoff := now.Add(-window)
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	return ts[i:]
}
