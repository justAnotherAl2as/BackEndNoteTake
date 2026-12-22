package main

import (
	"sync"
	"time"
)

// limiter slows down guessing. Wrong attempts are counted per key, such as a username at an address.
type limiter struct {
	mu   sync.Mutex
	now  func() time.Time
	keys map[string]*attempts
}
type attempts struct {
	count int
	until time.Time // No new attempt before this.
	last  time.Time
}

// rule: after `free` attempts, each further one waits twice as long as the one before.
type rule struct {
	key  string
	free int
}

const (
	firstWait   = 5 * time.Second
	longestWait = 5 * time.Minute // Short enough that nobody can lock a classmate out for a lesson.
	forgetAfter = 30 * time.Minute
)

func newLimiter(now func() time.Time) *limiter {
	return &limiter{now: now, keys: map[string]*attempts{}}
}

// begin counts an attempt before it is checked, so many at once can't slip through. It returns how long to wait,
// or 0 if the attempt may go ahead.
func (l *limiter) begin(rules ...rule) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.keys) > 10_000 {
		for k, a := range l.keys {
			if now.Sub(a.last) > forgetAfter {
				delete(l.keys, k)
			}
		}
	}
	for _, r := range rules {
		if a := l.keys[r.key]; a != nil && now.Before(a.until) {
			return a.until.Sub(now)
		}
	}
	for _, r := range rules {
		a := l.keys[r.key]
		if a == nil || now.Sub(a.last) > forgetAfter {
			a = &attempts{}
			l.keys[r.key] = a
		}
		a.count++
		a.last = now
		if over := a.count - r.free; over >= 0 {
			a.until = now.Add(min(firstWait<<min(over, 10), longestWait))
		}
	}
	return 0
}

// success takes the attempt back. The first rule, the most exact one, starts from zero again.
func (l *limiter) success(rules ...rule) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, r := range rules {
		a := l.keys[r.key]
		if a == nil {
			continue
		}
		a.count--
		if i == 0 || a.count <= 0 {
			delete(l.keys, r.key)
		} else if a.count < r.free {
			a.until = time.Time{}
		}
	}
}
