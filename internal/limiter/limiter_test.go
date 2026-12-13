package limiter

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

type fake struct{ t time.Time }

func (f *fake) now() time.Time { return f.t }

func TestSpacingAndMaxWait(t *testing.T) {
	f := &fake{time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)}
	l := New(12*time.Second, 0, 15*time.Second, "", f.now)
	if err := l.Reserve(context.Background()); err != nil { // first call starts now
		t.Fatal(err)
	}
	// second would wait 12 s (<=15 s): allowed, but the test must not block, so cancel its wait
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Reserve(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a slot at +12s (cancelled wait), got %v", err)
	}
	// third would wait 24 s > maxWait: refused with the wait
	err := l.Reserve(context.Background())
	var le *LimitError
	if !errors.As(err, &le) || le.RetryAfter != 24*time.Second {
		t.Fatalf("want LimitError 24s, got %v", err)
	}
}

func TestDailyCapRolloverPersist(t *testing.T) {
	f := &fake{time.Date(2026, 1, 5, 23, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "limiter.json")
	l := New(0, 2, time.Second, path, f.now)
	for i := 0; i < 2; i++ {
		if err := l.Reserve(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	l2 := New(0, 2, time.Second, path, f.now) // restart keeps the count
	err := l2.Reserve(context.Background())
	var le *LimitError
	if !errors.As(err, &le) || le.RetryAfter != time.Hour {
		t.Fatalf("want cap error retry 1h, got %v", err)
	}
	if u, c := l2.Usage(); u != 2 || c != 2 {
		t.Fatalf("usage %d/%d", u, c)
	}
	f.t = f.t.Add(time.Hour) // next UTC day
	if err := l2.Reserve(context.Background()); err != nil {
		t.Fatalf("new day must reset: %v", err)
	}
	if u, _ := l2.Usage(); u != 1 {
		t.Fatalf("usage after rollover %d", u)
	}
}

func TestPenalty(t *testing.T) {
	f := &fake{time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)}
	l := New(0, 0, 5*time.Second, "", f.now)
	l.Penalize(time.Minute)
	err := l.Reserve(context.Background())
	var le *LimitError
	if !errors.As(err, &le) || le.RetryAfter != time.Minute {
		t.Fatalf("want penalty refusal, got %v", err)
	}
	f.t = f.t.Add(time.Minute)
	if err := l.Reserve(context.Background()); err != nil {
		t.Fatal(err)
	}
}
