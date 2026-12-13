// Package limiter paces calls to the upstream API and enforces a daily cap.
package limiter

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LimitError says why a call was refused and when it may be tried again.
type LimitError struct {
	Reason     string
	RetryAfter time.Duration
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("%s (retry in %s)", e.Reason, e.RetryAfter.Round(time.Second))
}

// Limiter hands out upstream call slots. Safe for concurrent use.
type Limiter struct {
	minInterval time.Duration
	dailyCap    int
	maxWait     time.Duration
	statePath   string
	now         func() time.Time

	mu      sync.Mutex
	next    time.Time // earliest start of the next call
	penalty time.Time
	day     string
	used    int
}

// New returns a limiter. statePath, when not empty, keeps the daily counter
// across restarts. dailyCap 0 means unlimited.
func New(minInterval time.Duration, dailyCap int, maxWait time.Duration, statePath string, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	l := &Limiter{minInterval: minInterval, dailyCap: dailyCap, maxWait: maxWait, statePath: statePath, now: now}
	l.load()
	return l
}

type state struct {
	Day  string `json:"day"`
	Used int    `json:"used"`
}

func (l *Limiter) load() {
	if l.statePath == "" {
		return
	}
	b, err := os.ReadFile(l.statePath)
	if err != nil {
		return
	}
	var s state
	if json.Unmarshal(b, &s) == nil {
		l.day, l.used = s.Day, s.Used
	}
}

func (l *Limiter) save() {
	if l.statePath == "" {
		return
	}
	b, _ := json.Marshal(state{l.day, l.used})
	tmp := filepath.Join(filepath.Dir(l.statePath), ".limiter.tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, l.statePath)
	}
}

func (l *Limiter) rollLocked(now time.Time) {
	if d := now.UTC().Format("2006-01-02"); d != l.day {
		l.day, l.used = d, 0
	}
}

// Reserve claims the next slot and blocks until it starts. It refuses at once
// when the daily cap is reached or the wait would exceed maxWait.
func (l *Limiter) Reserve(ctx context.Context) error {
	l.mu.Lock()
	now := l.now()
	l.rollLocked(now)
	if l.dailyCap > 0 && l.used >= l.dailyCap {
		midnight := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day()+1, 0, 0, 0, 0, time.UTC)
		l.mu.Unlock()
		return &LimitError{Reason: fmt.Sprintf("daily cap of %d upstream calls reached", l.dailyCap), RetryAfter: midnight.Sub(now)}
	}
	start := now
	for _, t := range []time.Time{l.next, l.penalty} {
		if t.After(start) {
			start = t
		}
	}
	wait := start.Sub(now)
	if wait > l.maxWait {
		l.mu.Unlock()
		return &LimitError{Reason: "upstream rate limit", RetryAfter: wait}
	}
	l.next = start.Add(l.minInterval)
	l.used++
	l.save()
	l.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Penalize blocks new calls for d, after the upstream reported a rate limit.
func (l *Limiter) Penalize(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t := l.now().Add(d); t.After(l.penalty) {
		l.penalty = t
	}
}

// Usage returns the calls made today (UTC) and the cap.
func (l *Limiter) Usage() (used, cap int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollLocked(l.now())
	return l.used, l.dailyCap
}
