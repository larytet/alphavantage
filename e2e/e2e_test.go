//go:build e2e

// End-to-end tests: the real proxy image and an emulated Alpha Vantage in Docker Compose.
// Run: go test -tags=e2e -count=1 -timeout 10m ./e2e/...   (needs Docker)
package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	proxyURL = "http://127.0.0.1:18180"
	capURL   = "http://127.0.0.1:18181"
	emuURL   = "http://127.0.0.1:19100"
	proxyKey = "e2e-test-key-7f3a9c"
	project  = "avproxye2e"
)

func sh(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

func compose(args ...string) (string, error) {
	return sh("docker", append([]string{"compose", "-p", project, "-f", "docker-compose.yml"}, args...)...)
}

func TestMain(m *testing.M) {
	os.MkdirAll("build", 0o755)
	for _, b := range [][2]string{{"build/avproxy", "../cmd/avproxy"}, {"build/emulator", "./emulator"}} {
		c := exec.Command("go", "build", "-trimpath", "-o", b[0], b[1])
		c.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if out, err := c.CombinedOutput(); err != nil {
			fmt.Println("build failed:", string(out))
			os.Exit(1)
		}
	}
	compose("down", "-v")
	if out, err := compose("up", "-d", "--build"); err != nil {
		fmt.Println("compose up failed:", out)
		os.Exit(1)
	}
	code := 1
	if waitHealthy(proxyURL, capURL) {
		code = m.Run()
	} else {
		out, _ := compose("logs")
		fmt.Println("stack not healthy:\n", out)
	}
	compose("down", "-v")
	os.Exit(code)
}

func waitHealthy(proxies ...string) bool {
	for i := 0; i < 60; i++ {
		ok := true
		for _, u := range append([]string{emuURL + "/healthz"}, suffix(proxies, "/_proxy/healthz")...) {
			resp, err := http.Get(u)
			if err != nil || resp.StatusCode != 200 {
				ok = false
			}
			if resp != nil {
				resp.Body.Close()
			}
		}
		if ok {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func suffix(urls []string, s string) []string {
	var out []string
	for _, u := range urls {
		out = append(out, u+s)
	}
	return out
}

type resp struct {
	Status int
	H      http.Header
	Body   string
}

func (r resp) cache() string { return r.H.Get("X-Cache") }

func get(t testing.TB, base, path string, hdr ...string) resp {
	t.Helper()
	req, _ := http.NewRequest("GET", base+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, string(b)}
}

func emuPost(t testing.TB, path string) {
	t.Helper()
	res, err := http.Post(emuURL+path, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
}

type emuStats struct {
	Calls      int            `json:"calls"`
	ArrivalsUS []int64        `json:"arrivals_us"`
	KeysSeen   map[string]int `json:"keys_seen"`
	BySymbol   map[string]int `json:"by_symbol"`
}

func emu(t testing.TB) emuStats {
	t.Helper()
	res, err := http.Get(emuURL + "/_emu/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var s emuStats
	json.NewDecoder(res.Body).Decode(&s)
	return s
}

func fresh(t testing.TB) { t.Helper(); emuPost(t, "/_emu/reset") }

func mode(t testing.TB, m string) { t.Helper(); emuPost(t, "/_emu/mode?mode="+m) }

func quote(sym string) string { return "/query?function=GLOBAL_QUOTE&symbol=" + sym }

func expectCache(t *testing.T, r resp, want string) {
	t.Helper()
	if r.cache() != want {
		t.Fatalf("X-Cache=%q want %q (status %d body %.200s)", r.cache(), want, r.Status, r.Body)
	}
}

func expectCalls(t *testing.T, want int) {
	t.Helper()
	if got := emu(t).Calls; got != want {
		t.Fatalf("emulator calls=%d want %d", got, want)
	}
}

func TestE1MissThenHit(t *testing.T) {
	fresh(t)
	a, b := get(t, proxyURL, quote("E1")), get(t, proxyURL, quote("E1"))
	expectCache(t, a, "MISS")
	expectCache(t, b, "HIT")
	if a.Body != b.Body || !strings.Contains(a.Body, `"Global Quote"`) || a.Status != 200 {
		t.Fatalf("bodies: %s | %s", a.Body, b.Body)
	}
	expectCalls(t, 1)
}

func TestE2KeyNormalisation(t *testing.T) {
	fresh(t)
	expectCache(t, get(t, proxyURL, "/query?function=GLOBAL_QUOTE&symbol=E2X"), "MISS")
	expectCache(t, get(t, proxyURL, "/query?symbol=e2x&function=global_quote"), "HIT")
	expectCache(t, get(t, proxyURL, "/query?function=TIME_SERIES_INTRADAY&symbol=E2X&interval=5min"), "MISS")
	expectCache(t, get(t, proxyURL, "/query?function=TIME_SERIES_INTRADAY&symbol=E2X&interval=15min"), "MISS")
	expectCache(t, get(t, proxyURL, "/query?interval=5min&symbol=E2X&function=TIME_SERIES_INTRADAY"), "HIT")
	expectCalls(t, 3)
}

func TestE3ClientKeyIgnored(t *testing.T) {
	fresh(t)
	r := get(t, proxyURL, quote("E3")+"&apikey=CLIENTLEAK-123")
	if !strings.Contains(r.Body, `"Global Quote"`) {
		t.Fatalf("proxy key not used: %s", r.Body)
	}
	if k := emu(t).KeysSeen; len(k) != 1 || k[proxyKey] != 1 {
		t.Fatalf("emulator saw keys %v", k)
	}
}

func TestE4TTLByClass(t *testing.T) {
	fresh(t)
	q1 := get(t, proxyURL, quote("E4"))
	expectCache(t, get(t, proxyURL, "/query?function=TIME_SERIES_DAILY&symbol=E4"), "MISS")
	time.Sleep(2200 * time.Millisecond) // quote TTL is 2 s, series 1 h
	q2 := get(t, proxyURL, quote("E4"))
	expectCache(t, q2, "MISS")
	if q1.Body == q2.Body {
		t.Fatal("expected a fresh body after expiry")
	}
	expectCache(t, get(t, proxyURL, "/query?function=TIME_SERIES_DAILY&symbol=E4"), "HIT")
}

func TestE5Concurrent(t *testing.T) {
	fresh(t)
	var wg sync.WaitGroup
	bodies := make([]string, 50)
	for i := range bodies {
		wg.Add(1)
		go func() { defer wg.Done(); bodies[i] = get(t, proxyURL, quote("E5")).Body }()
	}
	wg.Wait()
	for _, b := range bodies {
		if b != bodies[0] {
			t.Fatal("bodies differ")
		}
	}
	expectCalls(t, 1)
}

func TestE6ErrorNotCached(t *testing.T) {
	fresh(t)
	mode(t, "error")
	r := get(t, proxyURL, quote("E6"))
	expectCache(t, r, "BYPASS")
	if r.Status != 200 || !strings.Contains(r.Body, "Error Message") || r.H.Get("X-Upstream-Error") != "error" {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	mode(t, "ok")
	r = get(t, proxyURL, quote("E6"))
	expectCache(t, r, "MISS")
	if !strings.Contains(r.Body, "Global Quote") {
		t.Fatal(r.Body)
	}
}

func TestE7RateLimitedUpstream(t *testing.T) {
	fresh(t)
	first := get(t, proxyURL, quote("E7"))
	expectCache(t, first, "MISS")
	time.Sleep(2200 * time.Millisecond) // E7 is now expired
	mode(t, "ratelimit")
	r := get(t, proxyURL, quote("E7C")) // nothing cached: the Note is relayed
	expectCache(t, r, "BYPASS")
	if !strings.Contains(r.Body, "Note") || r.H.Get("X-Upstream-Error") != "rate_limit" {
		t.Fatalf("%s", r.Body)
	}
	expectCalls(t, 2)
	s := get(t, proxyURL, quote("E7")) // penalty: stale, no upstream call
	expectCache(t, s, "STALE")
	if s.Body != first.Body {
		t.Fatal("stale body differs")
	}
	r = get(t, proxyURL, quote("E7D"))
	if r.Status != 429 || r.H.Get("Retry-After") == "" {
		t.Fatalf("want 429 in penalty, got %d", r.Status)
	}
	expectCalls(t, 2)
	mode(t, "ok")
	time.Sleep(3200 * time.Millisecond) // let the 3 s penalty end for the next tests
}

func TestE8UpstreamDown(t *testing.T) {
	fresh(t)
	first := get(t, proxyURL, quote("E8"))
	time.Sleep(2200 * time.Millisecond)
	mode(t, "down")
	s := get(t, proxyURL, quote("E8"))
	expectCache(t, s, "STALE")
	if s.Body != first.Body {
		t.Fatal("stale body differs")
	}
	expectCalls(t, 1+3) // the first fetch, then an attempt and two retries
	r := get(t, proxyURL, quote("E8NEW"))
	if r.Status != 502 || r.H.Get("X-Upstream-Error") != "unavailable" {
		t.Fatalf("want 502, got %d", r.Status)
	}
	mode(t, "ok")
}

func TestE9Pacing(t *testing.T) {
	fresh(t)
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			get(t, proxyURL, fmt.Sprintf("/query?function=TIME_SERIES_DAILY&symbol=E9%d", i))
		}()
	}
	wg.Wait()
	if el := time.Since(start); el < 450*time.Millisecond {
		t.Fatalf("6 calls at 100 ms spacing took only %s", el)
	}
	a := emu(t).ArrivalsUS
	if len(a) != 6 {
		t.Fatalf("calls=%d", len(a))
	}
	for i := 1; i < len(a); i++ {
		if gap := a[i] - a[i-1]; gap < 80_000 {
			t.Fatalf("arrivals %d and %d only %d us apart", i-1, i, gap)
		}
	}
}

func TestE10E11DailyCapAndRestart(t *testing.T) {
	fresh(t)
	for _, s := range []string{"C1", "C2", "C3"} {
		expectCache(t, get(t, capURL, quote(s)), "MISS")
	}
	if out, err := compose("restart", "proxycap"); err != nil {
		t.Fatal(out)
	}
	if !waitHealthy(capURL) {
		t.Fatal("proxycap did not come back")
	}
	expectCache(t, get(t, capURL, quote("C1")), "HIT") // persisted cache
	expectCalls(t, 3)
	for _, s := range []string{"C4", "C5"} {
		expectCache(t, get(t, capURL, quote(s)), "MISS")
	}
	r := get(t, capURL, quote("C6")) // sixth call of the day, counter survived the restart
	if r.Status != 429 || r.H.Get("Retry-After") == "" || !strings.Contains(r.Body, "Information") {
		t.Fatalf("want 429, got %d %s", r.Status, r.Body)
	}
	expectCalls(t, 5)
	time.Sleep(2200 * time.Millisecond)
	expectCache(t, get(t, capURL, quote("C1")), "STALE") // expired, cap reached: stale beats failing
	expectCalls(t, 5)
	var st struct {
		DailyUsed int `json:"daily_used"`
		DailyCap  int `json:"daily_cap"`
	}
	json.Unmarshal([]byte(get(t, capURL, "/_proxy/stats").Body), &st)
	if st.DailyUsed != 5 || st.DailyCap != 5 {
		t.Fatalf("stats %+v", st)
	}
}

func TestE12CSV(t *testing.T) {
	fresh(t)
	q := "/query?function=TIME_SERIES_DAILY&symbol=E12&datatype=csv"
	a, b := get(t, proxyURL, q), get(t, proxyURL, q)
	expectCache(t, a, "MISS")
	expectCache(t, b, "HIT")
	if !strings.HasPrefix(b.Body, "timestamp,open") || b.H.Get("Content-Type") != "text/csv" {
		t.Fatalf("%q %q", b.H.Get("Content-Type"), b.Body)
	}
	l := "/query?function=LISTING_STATUS"
	expectCache(t, get(t, proxyURL, l), "MISS")
	expectCache(t, get(t, proxyURL, l), "HIT")
}

func TestE13StatsAndHealth(t *testing.T) {
	fresh(t)
	type S struct {
		Requests, Hit, Miss, UpstreamCalls int64
		CacheEntries                       int `json:"cache_entries"`
	}
	read := func() S {
		var raw map[string]float64
		json.Unmarshal([]byte(get(t, proxyURL, "/_proxy/stats").Body), &raw)
		return S{int64(raw["requests"]), int64(raw["hit"]), int64(raw["miss"]), int64(raw["upstream_calls"]), int(raw["cache_entries"])}
	}
	before := read()
	get(t, proxyURL, quote("E13"))
	get(t, proxyURL, quote("E13"))
	get(t, proxyURL, quote("E13"))
	after := read()
	if after.Requests-before.Requests != 3 || after.Hit-before.Hit != 2 || after.Miss-before.Miss != 1 || after.UpstreamCalls-before.UpstreamCalls != 1 {
		t.Fatalf("before %+v after %+v", before, after)
	}
	if after.CacheEntries <= before.CacheEntries && before.CacheEntries == 0 {
		t.Fatal("cache_entries not counted")
	}
	m := get(t, proxyURL, "/_proxy/metrics").Body
	if !strings.Contains(m, `avproxy_requests_total{cache="HIT"}`) || !strings.Contains(m, "avproxy_upstream_calls_total") {
		t.Fatal(m)
	}
	if get(t, proxyURL, "/_proxy/healthz").Status != 200 {
		t.Fatal("healthz")
	}
}

func TestE15ConcurrentMixAcrossTTL(t *testing.T) {
	fresh(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	bad := []string{}
	for w := 0; w < 20; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				r := get(t, proxyURL, quote(fmt.Sprintf("M%d", (w+i)%10)))
				var v map[string]map[string]string
				if r.Status != 200 || json.Unmarshal([]byte(r.Body), &v) != nil || v["Global Quote"]["01. symbol"] == "" {
					mu.Lock()
					bad = append(bad, fmt.Sprintf("%d %.80s", r.Status, r.Body))
					mu.Unlock()
				}
				time.Sleep(300 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	if len(bad) > 0 {
		t.Fatalf("%d bad answers, first: %s", len(bad), bad[0])
	}
	// about 3.3 s of traffic with a 2 s TTL: at most three windows per key
	if c := emu(t).Calls; c > 30 || c < 10 {
		t.Fatalf("upstream calls %d outside 10..30", c)
	}
}

func TestE16ImmutablePastMonth(t *testing.T) {
	fresh(t)
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	q := func(m time.Time) string {
		return "/query?function=TIME_SERIES_INTRADAY&symbol=E16&interval=5min&month=" + m.Format("2006-01")
	}
	past, running := q(thisMonth.AddDate(0, -1, 0)), q(thisMonth)
	expectCache(t, get(t, proxyURL, past), "MISS")
	expectCache(t, get(t, proxyURL, running), "MISS")
	time.Sleep(2200 * time.Millisecond)               // intraday is quote class: 2 s here
	expectCache(t, get(t, proxyURL, past), "HIT")     // the month has ended: never expires
	expectCache(t, get(t, proxyURL, running), "MISS") // still running: normal TTL
	expectCalls(t, 3)
	if r := get(t, proxyURL, past, "X-Cache-Control", "no-cache"); r.cache() != "MISS" {
		t.Fatalf("no-cache must refresh: %s", r.cache())
	}
}

func countPoints(t *testing.T, body string) (n int, first, last string, size string) {
	t.Helper()
	var v struct {
		Meta map[string]string          `json:"Meta Data"`
		TS   map[string]json.RawMessage `json:"Time Series (Daily)"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	i, j := strings.Index(body, `"20`), strings.LastIndex(body, `"20`)
	return len(v.TS), body[i+1 : i+11], body[j+1 : j+11], v.Meta["4. Output Size"]
}

func TestE17CompactFromFull(t *testing.T) {
	fresh(t)
	full := get(t, proxyURL, "/query?function=TIME_SERIES_DAILY&symbol=E17&outputsize=full")
	expectCache(t, full, "MISS")
	if n, _, _, size := countPoints(t, full.Body); n != 250 || size != "Full size" {
		t.Fatalf("full: %d %s", n, size)
	}
	for _, q := range []string{"&outputsize=compact", ""} {
		r := get(t, proxyURL, "/query?function=TIME_SERIES_DAILY&symbol=E17"+q)
		expectCache(t, r, "HIT")
		n, first, _, size := countPoints(t, r.Body)
		if n != 100 || size != "Compact" || first != "2026-12-11" {
			t.Fatalf("%q: points=%d size=%s newest=%s", q, n, size, first)
		}
	}
	csv := "/query?function=TIME_SERIES_DAILY&symbol=E17&datatype=csv"
	expectCache(t, get(t, proxyURL, csv+"&outputsize=full"), "MISS")
	r := get(t, proxyURL, csv)
	expectCache(t, r, "HIT")
	if r.H.Get("X-Cache-Derived") != "full" || strings.Count(r.Body, "\n") != 101 || r.H.Get("Content-Type") != "text/csv" {
		t.Fatalf("csv: derived=%q lines=%d", r.H.Get("X-Cache-Derived"), strings.Count(r.Body, "\n"))
	}
	expectCalls(t, 2) // one JSON full, one CSV full; both compacts were free
	// the other way round it cannot work
	expectCache(t, get(t, proxyURL, "/query?function=TIME_SERIES_DAILY&symbol=E17B"), "MISS")
	expectCache(t, get(t, proxyURL, "/query?function=TIME_SERIES_DAILY&symbol=E17B&outputsize=full"), "MISS")
}

// Runs last: the logs of both proxies must not contain any key.
func TestE14NoKeyInLogs(t *testing.T) {
	out, err := compose("logs", "proxy", "proxycap")
	if err != nil {
		t.Fatal(out)
	}
	if !strings.Contains(out, "function=GLOBAL_QUOTE") {
		t.Fatalf("no request lines in logs:\n%.500s", out)
	}
	for _, secret := range []string{proxyKey, "CLIENTLEAK"} {
		if strings.Contains(out, secret) {
			t.Fatalf("logs contain %q", secret)
		}
	}
}
