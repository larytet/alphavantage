package store

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func newClock() *clock { return &clock{t: time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)} }

func entry(c *clock, key, body string, ttl time.Duration) Entry {
	return Entry{Key: key, Fetched: c.now(), Expires: c.now().Add(ttl), ContentType: "application/json", Body: []byte(body)}
}

func TestPutGetPersist(t *testing.T) {
	c, dir := newClock(), filepath.Join(t.TempDir(), "cache")
	s, err := Open(dir, 0, time.Hour, c.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(entry(c, "k1", `{"a":1}`, time.Minute)); err != nil {
		t.Fatal(err)
	}
	s2, _ := Open(dir, 0, time.Hour, c.now) // reopen: survives a restart
	e, ok := s2.Get("k1")
	if !ok || string(e.Body) != `{"a":1}` || e.ContentType != "application/json" {
		t.Fatalf("got %+v %v", e, ok)
	}
	if n, b := s2.Stats(); n != 1 || b == 0 {
		t.Fatalf("stats %d %d", n, b)
	}
	st, _ := os.Stat(dir)
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %o", st.Mode().Perm())
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.av"))
	fi, _ := os.Stat(files[0])
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %o", fi.Mode().Perm())
	}
}

func TestStaleWindow(t *testing.T) {
	c := newClock()
	s, _ := Open(t.TempDir(), 0, time.Hour, c.now)
	s.Put(entry(c, "k", "x", time.Minute))
	c.add(30 * time.Minute) // expired, inside stale window
	if _, ok := s.Get("k"); !ok {
		t.Fatal("expired entry must still be returned within stale window")
	}
	c.add(time.Hour)
	if _, ok := s.Get("k"); ok {
		t.Fatal("entry past stale window must be gone")
	}
	if n, _ := s.Stats(); n != 0 {
		t.Fatal("index not cleaned")
	}
}

func TestCorruptAndLeftovers(t *testing.T) {
	c, dir := newClock(), t.TempDir()
	s, _ := Open(dir, 0, time.Hour, c.now)
	s.Put(entry(c, "good", "ok", time.Minute))
	s.Put(entry(c, "bad", "will be damaged", time.Minute))
	os.WriteFile(filepath.Join(dir, "x.av.tmp123"), []byte("partial"), 0o600)
	bad := filepath.Join(dir, fileName("bad"))
	raw, _ := os.ReadFile(bad)
	os.WriteFile(bad, raw[:len(raw)-4], 0o600) // truncated
	s2, err := Open(dir, 0, time.Hour, c.now)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := s2.Stats(); n != 1 {
		t.Fatalf("want 1 entry, got %d", n)
	}
	if _, ok := s2.Get("bad"); ok {
		t.Fatal("corrupt entry served")
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*.tmp*")); len(m) != 0 {
		t.Fatalf("leftover temp files %v", m)
	}
	// damage after indexing is caught on Get
	os.WriteFile(filepath.Join(dir, fileName("good")), []byte("garbage"), 0o600)
	if _, ok := s2.Get("good"); ok {
		t.Fatal("damaged entry served")
	}
}

func TestSizeCapEvictsOldestExpiry(t *testing.T) {
	c := newClock()
	body := strings.Repeat("x", 1000)
	s, _ := Open(t.TempDir(), 2500, time.Hour, c.now)
	s.Put(entry(c, "late", body, 3*time.Hour))
	s.Put(entry(c, "early", body, time.Minute))
	s.Put(entry(c, "new", body, 2*time.Hour)) // over cap: "early" goes
	if _, ok := s.Get("early"); ok {
		t.Fatal("oldest expiry should be evicted")
	}
	for _, k := range []string{"late", "new"} {
		if _, ok := s.Get(k); !ok {
			t.Fatalf("%s evicted", k)
		}
	}
	if _, b := s.Stats(); b > 2500 {
		t.Fatalf("over cap: %d", b)
	}
}

func TestOverwriteKeepsAccounting(t *testing.T) {
	c := newClock()
	s, _ := Open(t.TempDir(), 0, time.Hour, c.now)
	s.Put(entry(c, "k", "aaaa", time.Minute))
	_, b1 := s.Stats()
	s.Put(entry(c, "k", "aaaa", time.Minute))
	if n, b2 := s.Stats(); n != 1 || b1 != b2 {
		t.Fatalf("n=%d b1=%d b2=%d", n, b1, b2)
	}
}
