package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/larytet/alphavantage/internal/limiter"
	"github.com/larytet/alphavantage/internal/store"
)

const proxyKey = "SECRETKEY123"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// upstream is a fake Alpha Vantage.
type upstream struct {
	calls atomic.Int64
	mode  atomic.Value // string
	keys  sync.Map     // apikeys seen
	seq   atomic.Int64
	delay time.Duration
	srv   *httptest.Server
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{}
	u.mode.Store("ok")
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.calls.Add(1)
		u.keys.Store(r.URL.Query().Get("apikey"), true)
		time.Sleep(u.delay)
		switch u.mode.Load().(string) {
		case "error":
			io.WriteString(w, `{"Error Message":"Invalid API call."}`)
		case "note":
			io.WriteString(w, `{"Note":"Thank you! 5 calls per minute"}`)
		case "5xx":
			http.Error(w, "boom", 503)
		case "garbage":
			io.WriteString(w, "<html>oops</html>")
		default:
			if r.URL.Query().Get("function") == "TIME_SERIES_DAILY" && r.URL.Query().Get("datatype") != "csv" {
				n, size := 100, "Compact"
				if r.URL.Query().Get("outputsize") == "full" {
					n, size = 250, "Full size"
				}
				io.WriteString(w, dailySeries(n, size))
				return
			}
			if r.URL.Query().Get("datatype") == "csv" {
				w.Header().Set("Content-Type", "text/csv")
				io.WriteString(w, "timestamp,close\n2025-01-02,1.5\n")
				return
			}
			io.WriteString(w, `{"Global Quote":{"01. symbol":"`+r.URL.Query().Get("symbol")+`","seq":"`+
				string(rune('0'+u.seq.Add(1)%10))+`"}}`)
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func dailySeries(n int, size string) string {
	var b strings.Builder
	b.WriteString(`{"Meta Data":{"2. Symbol":"IBM","4. Output Size":"` + size + `"},"Time Series (Daily)":{`)
	d := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"` + d.AddDate(0, 0, -i).Format("2006-01-02") + `":{"4. close":"1.5"}`)
	}
	return b.String() + "}}"
}

func points(t *testing.T, body string) int {
	var v struct {
		TS map[string]any `json:"Time Series (Daily)"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	return len(v.TS)
}

type rig struct {
	u   *upstream
	clk *clock
	h   *Server
	log *bytes.Buffer
	lim *limiter.Limiter
}

func newRig(t *testing.T, minInterval time.Duration, dailyCap int) *rig {
	u := newUpstream(t)
	clk := &clock{t: time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)}
	st, err := store.Open(t.TempDir(), 0, 24*time.Hour, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	lim := limiter.New(minInterval, dailyCap, time.Millisecond*50, "", clk.now)
	var buf bytes.Buffer
	h := New(Config{
		Upstream: u.srv.URL, APIKey: proxyKey, Retries: 2, RetryBackoff: time.Millisecond, Penalty: time.Minute,
		Timeout: 2 * time.Second, Log: log.New(&buf, "", 0), Now: clk.now,
	}, st, lim)
	return &rig{u: u, clk: clk, h: h, log: &buf, lim: lim}
}

func (r *rig) get(t *testing.T, target string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", target, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

func xc(w *httptest.ResponseRecorder) string { return w.Header().Get("X-Cache") }

func TestMissThenHitAndExpiry(t *testing.T) {
	r := newRig(t, 0, 0)
	a := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM")
	b := r.get(t, "/query?symbol=ibm&function=global_quote&apikey=clientkey")
	if xc(a) != "MISS" || xc(b) != "HIT" || a.Body.String() != b.Body.String() {
		t.Fatalf("got %s/%s", xc(a), xc(b))
	}
	if a.Header().Get("X-Cache-Upstream-Calls") != "1" || b.Header().Get("X-Cache-Upstream-Calls") != "0" {
		t.Fatal("upstream call header")
	}
	if r.u.calls.Load() != 1 {
		t.Fatalf("calls=%d", r.u.calls.Load())
	}
	r.clk.add(61 * time.Second) // quote TTL is 1 min
	if c := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM"); xc(c) != "MISS" || r.u.calls.Load() != 2 {
		t.Fatalf("expected refetch, got %s calls=%d", xc(c), r.u.calls.Load())
	}
	if d := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM"); xc(d) != "HIT" || d.Header().Get("X-Cache-Age") != "0" {
		t.Fatalf("got %s age %s", xc(d), d.Header().Get("X-Cache-Age"))
	}
}

func TestKeyNeverForwardedOrLogged(t *testing.T) {
	r := newRig(t, 0, 0)
	r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM&apikey=CLIENTSECRET")
	seen := map[string]bool{}
	r.u.keys.Range(func(k, _ any) bool { seen[k.(string)] = true; return true })
	if len(seen) != 1 || !seen[proxyKey] {
		t.Fatalf("upstream saw keys %v", seen)
	}
	if strings.Contains(r.log.String(), "CLIENTSECRET") || strings.Contains(r.log.String(), proxyKey) {
		t.Fatalf("key in log: %s", r.log)
	}
	// unreachable upstream: error text must not contain the key (it is in the URL)
	r.u.srv.Close()
	r.clk.add(time.Hour)
	w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=MSFT")
	if w.Code != 502 || strings.Contains(w.Body.String(), proxyKey) || strings.Contains(r.log.String(), proxyKey) {
		t.Fatalf("code %d body %s log %s", w.Code, w.Body, r.log)
	}
}

func TestErrorBodiesNotCached(t *testing.T) {
	r := newRig(t, 0, 0)
	r.u.mode.Store("error")
	w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=ZZZ")
	if xc(w) != "BYPASS" || !strings.Contains(w.Body.String(), "Error Message") || w.Header().Get("X-Upstream-Error") != "error" || w.Code != 200 {
		t.Fatalf("%d %s %s", w.Code, xc(w), w.Body)
	}
	r.u.mode.Store("ok")
	if w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=ZZZ"); xc(w) != "MISS" || !strings.Contains(w.Body.String(), "Global Quote") {
		t.Fatal("error must not have been cached")
	}
	r.u.mode.Store("garbage")
	if w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=GGG"); w.Code != 502 || w.Header().Get("X-Upstream-Error") != "invalid" {
		t.Fatalf("garbage: %d", w.Code)
	}
}

func TestStaleOnFailures(t *testing.T) {
	for _, mode := range []string{"note", "5xx", "garbage"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t, 0, 0)
			first := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM")
			r.clk.add(time.Hour)
			r.u.mode.Store(mode)
			w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM")
			if xc(w) != "STALE" || w.Body.String() != first.Body.String() || w.Header().Get("X-Cache-Age") != "3600" {
				t.Fatalf("%s: %s age=%s", mode, xc(w), w.Header().Get("X-Cache-Age"))
			}
		})
	}
}

func TestNoteRelayedAndPenalty(t *testing.T) {
	r := newRig(t, 0, 0)
	r.u.mode.Store("note")
	w := r.get(t, "/query?function=OVERVIEW&symbol=IBM")
	if xc(w) != "BYPASS" || w.Header().Get("X-Upstream-Error") != "rate_limit" || !strings.Contains(w.Body.String(), "Note") {
		t.Fatalf("%s %s", xc(w), w.Body)
	}
	before := r.u.calls.Load()
	r.u.mode.Store("ok")
	w = r.get(t, "/query?function=OVERVIEW&symbol=IBM") // inside the penalty: no upstream call
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || r.u.calls.Load() != before {
		t.Fatalf("code %d calls %d->%d", w.Code, before, r.u.calls.Load())
	}
	r.clk.add(61 * time.Second)
	if w := r.get(t, "/query?function=OVERVIEW&symbol=IBM"); xc(w) != "MISS" {
		t.Fatalf("after penalty: %s", xc(w))
	}
}

func TestRetriesOn5xx(t *testing.T) {
	r := newRig(t, 0, 0)
	r.u.mode.Store("5xx")
	w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM")
	if w.Code != 502 || r.u.calls.Load() != 3 || w.Header().Get("X-Cache-Upstream-Calls") != "3" {
		t.Fatalf("code %d calls %d", w.Code, r.u.calls.Load())
	}
	if used, _ := r.lim.Usage(); used != 3 {
		t.Fatalf("each attempt must count against the limiter, used=%d", used)
	}
}

func TestDailyCap(t *testing.T) {
	r := newRig(t, 0, 2)
	r.get(t, "/query?function=GLOBAL_QUOTE&symbol=A")
	r.get(t, "/query?function=GLOBAL_QUOTE&symbol=B")
	w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=C")
	if w.Code != 429 || !strings.Contains(w.Body.String(), "Information") || w.Header().Get("Retry-After") == "" {
		t.Fatalf("code %d %s", w.Code, w.Body)
	}
	if w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=A"); xc(w) != "HIT" {
		t.Fatal("cached entries are still served at the cap")
	}
	r.clk.add(time.Minute + time.Second) // A expired
	if w := r.get(t, "/query?function=GLOBAL_QUOTE&symbol=A"); xc(w) != "STALE" {
		t.Fatalf("stale at the cap expected, got %s", xc(w))
	}
	if r.u.calls.Load() != 2 {
		t.Fatalf("calls=%d", r.u.calls.Load())
	}
}

func TestSingleFlight(t *testing.T) {
	r := newRig(t, 0, 0)
	r.u.delay = 100 * time.Millisecond
	var wg sync.WaitGroup
	bodies := make([]string, 100)
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bodies[i] = r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM").Body.String()
		}()
	}
	wg.Wait()
	if r.u.calls.Load() != 1 {
		t.Fatalf("calls=%d", r.u.calls.Load())
	}
	for _, b := range bodies {
		if b != bodies[0] || !strings.Contains(b, "Global Quote") {
			t.Fatal("bodies differ")
		}
	}
}

func TestRequestValidation(t *testing.T) {
	r := newRig(t, 0, 0)
	if w := r.get(t, "/query?symbol=IBM"); w.Code != 400 || !strings.Contains(w.Body.String(), "Error Message") || r.u.calls.Load() != 0 {
		t.Fatalf("missing function: %d", w.Code)
	}
	if w := r.get(t, "/nope"); w.Code != 404 {
		t.Fatal("404")
	}
	req := httptest.NewRequest("POST", "/query?function=GLOBAL_QUOTE", nil)
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	if w.Code != 405 || w.Header().Get("Allow") == "" {
		t.Fatalf("405: %d", w.Code)
	}
}

func TestCacheControl(t *testing.T) {
	r := newRig(t, 0, 0)
	q := "/query?function=GLOBAL_QUOTE&symbol=IBM"
	if w := r.get(t, q, "X-Cache-Control", "only-if-cached"); w.Code != 504 || r.u.calls.Load() != 0 {
		t.Fatalf("only-if-cached miss: %d", w.Code)
	}
	r.get(t, q)
	if w := r.get(t, q, "X-Cache-Control", "no-cache"); xc(w) != "MISS" || r.u.calls.Load() != 2 {
		t.Fatalf("no-cache: %s calls=%d", xc(w), r.u.calls.Load())
	}
	if w := r.get(t, q, "X-Cache-Control", "only-if-cached"); xc(w) != "HIT" || r.u.calls.Load() != 2 {
		t.Fatal("only-if-cached hit")
	}
}

func TestCSV(t *testing.T) {
	r := newRig(t, 0, 0)
	q := "/query?function=TIME_SERIES_DAILY&symbol=IBM&datatype=csv"
	a, b := r.get(t, q), r.get(t, q)
	if xc(a) != "MISS" || xc(b) != "HIT" || b.Header().Get("Content-Type") != "text/csv" || !strings.HasPrefix(b.Body.String(), "timestamp,close") {
		t.Fatalf("%s %s %q", xc(a), xc(b), b.Header().Get("Content-Type"))
	}
	if json := r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM"); xc(json) != "MISS" {
		t.Fatal("csv and json must be different entries")
	}
}

func TestPacing(t *testing.T) {
	// real clock: 4 distinct keys at 40 ms spacing need at least 120 ms
	u := newUpstream(t)
	st, _ := store.Open(t.TempDir(), 0, time.Hour, nil)
	lim := limiter.New(40*time.Millisecond, 0, time.Second, "", nil)
	h := New(Config{Upstream: u.srv.URL, APIKey: proxyKey}, st, lim)
	start := time.Now()
	var wg sync.WaitGroup
	for _, s := range []string{"A", "B", "C", "D"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/query?function=GLOBAL_QUOTE&symbol="+s, nil))
		}()
	}
	wg.Wait()
	if el := time.Since(start); el < 120*time.Millisecond {
		t.Fatalf("not paced: %s", el)
	}
}

func TestStatsAndHealth(t *testing.T) {
	r := newRig(t, 0, 25)
	r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM")
	r.get(t, "/query?function=GLOBAL_QUOTE&symbol=IBM")
	m := r.get(t, "/_proxy/metrics").Body.String()
	for _, want := range []string{`avproxy_requests_total{cache="HIT"} 1`, `avproxy_requests_total{cache="MISS"} 1`, "avproxy_upstream_calls_total 1", "avproxy_daily_used 1", "avproxy_daily_cap 25", "avproxy_cache_entries 1"} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %q\n%s", want, m)
		}
	}
	if w := r.get(t, "/_proxy/stats"); !strings.Contains(w.Body.String(), `"hit_ratio":0.5`) {
		t.Fatalf("stats: %s", w.Body)
	}
	if w := r.get(t, "/_proxy/healthz"); w.Code != 200 {
		t.Fatal("healthz")
	}
}

func BenchmarkHit(b *testing.B) {
	st, _ := store.Open(b.TempDir(), 0, time.Hour, nil)
	big := strings.Repeat("x", 1<<20)
	st.Put(store.Entry{Key: "function=GLOBAL_QUOTE&symbol=IBM", Expires: time.Now().Add(time.Hour), Body: []byte(`{"d":"` + big + `"}`)})
	h := New(Config{APIKey: "k"}, st, limiter.New(0, 0, 0, "", nil))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/query?function=GLOBAL_QUOTE&symbol=IBM", nil))
	}
}

func TestImmutablePastPeriodNeverExpires(t *testing.T) {
	r := newRig(t, 0, 0)
	past := "/query?function=TIME_SERIES_INTRADAY&symbol=IBM&interval=5min&month=2025-11" // quote class: 1 min TTL
	live := "/query?function=TIME_SERIES_INTRADAY&symbol=IBM&interval=5min&month=2026-01" // the clock is in January 2026
	r.get(t, past)
	r.get(t, live)
	r.clk.add(400 * 24 * time.Hour) // far beyond every TTL and the 24 h stale window
	if w := r.get(t, past); xc(w) != "HIT" {
		t.Fatalf("past month must stay cached, got %s", xc(w))
	}
	if r.u.calls.Load() != 2 {
		t.Fatalf("calls=%d", r.u.calls.Load())
	}
	// the other month is in the past by now, but it was stored as a running month with the normal TTL
	if w := r.get(t, live); xc(w) == "HIT" {
		t.Fatal("a month that was still running when fetched must expire")
	}
	if w := r.get(t, past, "X-Cache-Control", "no-cache"); xc(w) != "MISS" {
		t.Fatalf("no-cache must refresh an immutable entry, got %s", xc(w))
	}
}

func TestImmutableCanBeDisabled(t *testing.T) {
	r := newRig(t, 0, 0)
	r.h.cfg.NoImmutable = true
	q := "/query?function=TIME_SERIES_INTRADAY&symbol=IBM&interval=5min&month=2025-11"
	r.get(t, q)
	r.clk.add(2 * time.Minute)
	if w := r.get(t, q); xc(w) != "MISS" {
		t.Fatalf("got %s", xc(w))
	}
}

func TestImmutableRespectsTTLZero(t *testing.T) {
	r := newRig(t, 0, 0)
	r.h.cfg.TTL = map[string]time.Duration{"TIME_SERIES_INTRADAY": 0}
	q := "/query?function=TIME_SERIES_INTRADAY&symbol=IBM&month=2025-11"
	r.get(t, q)
	if w := r.get(t, q); xc(w) != "MISS" {
		t.Fatalf("ttl 0 means do not cache, got %s", xc(w))
	}
}

func TestCompactDerivedFromFull(t *testing.T) {
	r := newRig(t, 0, 0)
	full := r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM&outputsize=full")
	if xc(full) != "MISS" || points(t, full.Body.String()) != 250 {
		t.Fatalf("full: %s %d", xc(full), points(t, full.Body.String()))
	}
	w := r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM&outputsize=compact")
	if xc(w) != "HIT" || w.Header().Get("X-Cache-Derived") != "full" || points(t, w.Body.String()) != 100 ||
		!strings.Contains(w.Body.String(), `"Compact"`) || w.Header().Get("X-Cache-Upstream-Calls") != "0" {
		t.Fatalf("compact: %s derived=%q points=%d", xc(w), w.Header().Get("X-Cache-Derived"), points(t, w.Body.String()))
	}
	// compact is the default, so this is the same entry, now stored: an ordinary hit
	if w := r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM"); xc(w) != "HIT" || w.Header().Get("X-Cache-Derived") != "" || points(t, w.Body.String()) != 100 {
		t.Fatalf("default: %s derived=%q", xc(w), w.Header().Get("X-Cache-Derived"))
	}
	if r.u.calls.Load() != 1 {
		t.Fatalf("calls=%d", r.u.calls.Load())
	}
	if !strings.Contains(r.get(t, "/_proxy/metrics").Body.String(), "avproxy_derived_total 1") {
		t.Fatal("derived counter")
	}
}

func TestCompactNotDerivedWhenFullIsMissingOrExpired(t *testing.T) {
	r := newRig(t, 0, 0)
	// compact first: full cannot be derived from it
	r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM")
	if w := r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM&outputsize=full"); xc(w) != "MISS" || points(t, w.Body.String()) != 250 {
		t.Fatalf("full after compact: %s", xc(w))
	}
	// an expired full is not a source: the series TTL is 1 h
	r2 := newRig(t, 0, 0)
	r2.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM&outputsize=full")
	r2.clk.add(2 * time.Hour)
	if w := r2.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM"); xc(w) != "MISS" || w.Header().Get("X-Cache-Derived") != "" {
		t.Fatalf("expired full: %s", xc(w))
	}
	// other symbols and other functions are not sources either
	r3 := newRig(t, 0, 0)
	r3.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM&outputsize=full")
	if w := r3.get(t, "/query?function=TIME_SERIES_DAILY&symbol=MSFT"); xc(w) != "MISS" {
		t.Fatalf("other symbol: %s", xc(w))
	}
	// no-cache bypasses derivation
	if w := r3.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM", "X-Cache-Control", "no-cache"); xc(w) != "MISS" {
		t.Fatalf("no-cache: %s", xc(w))
	}
}

func TestCompactDerivedCSV(t *testing.T) {
	r := newRig(t, 0, 0)
	r.u.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.u.calls.Add(1)
		w.Header().Set("Content-Type", "text/csv")
		var b strings.Builder
		b.WriteString("timestamp,close\n")
		for i := 0; i < 250; i++ {
			b.WriteString("2026-01-01," + strings.Repeat("9", 1) + "\n")
		}
		io.WriteString(w, b.String())
	})
	r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM&outputsize=full&datatype=csv")
	w := r.get(t, "/query?function=TIME_SERIES_DAILY&symbol=IBM&datatype=csv")
	if xc(w) != "HIT" || w.Header().Get("X-Cache-Derived") != "full" || strings.Count(w.Body.String(), "\n") != 101 || w.Header().Get("Content-Type") != "text/csv" {
		t.Fatalf("%s lines=%d ct=%q", xc(w), strings.Count(w.Body.String(), "\n"), w.Header().Get("Content-Type"))
	}
	if r.u.calls.Load() != 1 {
		t.Fatal("calls")
	}
}
