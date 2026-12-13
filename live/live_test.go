//go:build live

// Live test: exactly one call to the real Alpha Vantage API, never more than one a minute.
// Run: go test -tags=live -count=1 -v ./live/...
// The key is read from ~/.config/alphavantage.key (or $ALPHAVANTAGE_KEY_FILE) and is never printed.
package live

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/larytet/alphavantage/internal/limiter"
	"github.com/larytet/alphavantage/internal/proxy"
	"github.com/larytet/alphavantage/internal/store"
)

func TestLiveGlobalQuote(t *testing.T) {
	keyFile := os.Getenv("ALPHAVANTAGE_KEY_FILE")
	if keyFile == "" {
		home, _ := os.UserHomeDir()
		keyFile = filepath.Join(home, ".config", "alphavantage.key")
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		t.Skipf("no key file: %v", err)
	}
	key := strings.TrimSpace(string(raw))

	// Guard: at most one real call per minute across runs. The stamp is written before the call.
	cacheHome, _ := os.UserCacheDir()
	stamp := filepath.Join(cacheHome, "alphavantage-proxy", "live-last-call")
	if b, err := os.ReadFile(stamp); err == nil {
		if ns, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil {
			if since := time.Since(time.Unix(0, ns)); since < 61*time.Second {
				t.Skipf("last live call was %s ago; wait %s", since.Round(time.Second), (61*time.Second - since).Round(time.Second))
			}
		}
	}
	os.MkdirAll(filepath.Dir(stamp), 0o700)
	os.WriteFile(stamp, []byte(strconv.FormatInt(time.Now().UnixNano(), 10)), 0o600)

	dir := t.TempDir()
	st, err := store.Open(dir, 0, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	lim := limiter.New(time.Minute, 3, time.Second, "", nil) // one call a minute, no retries below
	srv := proxy.New(proxy.Config{Upstream: "https://www.alphavantage.co", APIKey: key, Retries: 0, Timeout: 30 * time.Second}, st, lim)

	do := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest("GET", "/query?function=GLOBAL_QUOTE&symbol=IBM", nil))
		return w
	}
	first := do()
	if first.Header().Get("X-Cache") != "MISS" || first.Header().Get("X-Cache-Upstream-Calls") != "1" {
		t.Fatalf("first: status %d X-Cache=%q upstream-error=%q body=%.300s",
			first.Code, first.Header().Get("X-Cache"), first.Header().Get("X-Upstream-Error"), strings.ReplaceAll(first.Body.String(), key, "***"))
	}
	var v map[string]map[string]string
	if err := json.Unmarshal(first.Body.Bytes(), &v); err != nil || v["Global Quote"]["01. symbol"] != "IBM" {
		t.Fatalf("unexpected body: %.300s", first.Body.String())
	}
	t.Logf("real answer: price %s, trading day %s", v["Global Quote"]["05. price"], v["Global Quote"]["07. latest trading day"])

	second := do()
	if second.Header().Get("X-Cache") != "HIT" || second.Body.String() != first.Body.String() {
		t.Fatalf("second: X-Cache=%q", second.Header().Get("X-Cache"))
	}
	if used, _ := lim.Usage(); used != 1 {
		t.Fatalf("real calls made: %d, want 1", used)
	}
}
