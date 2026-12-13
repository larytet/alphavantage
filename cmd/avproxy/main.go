// Command avproxy is a caching proxy for the Alpha Vantage API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/larytet/alphavantage/internal/limiter"
	"github.com/larytet/alphavantage/internal/proxy"
	"github.com/larytet/alphavantage/internal/store"
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

func envDur(name string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

func parseTTL(spec string) (map[string]time.Duration, error) {
	m := map[string]time.Duration{}
	for _, p := range strings.Split(spec, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		name, val, ok := strings.Cut(p, "=")
		d, err := time.ParseDuration(val)
		if !ok || err != nil || d < 0 {
			return nil, fmt.Errorf("bad ttl %q, want NAME=duration", p)
		}
		m[strings.ToUpper(strings.TrimSpace(name))] = d
	}
	return m, nil
}

func loadKey(keyFile string) (string, error) {
	if k := strings.TrimSpace(os.Getenv("AV_API_KEY")); k != "" {
		return k, nil
	}
	if keyFile == "" {
		return "", errors.New("no API key: set AV_API_KEY or -key-file")
	}
	st, err := os.Stat(keyFile)
	if err != nil {
		return "", err
	}
	if st.Mode().Perm()&0o077 != 0 {
		log.Printf("warning: %s is readable by other users (mode %o)", keyFile, st.Mode().Perm())
	}
	b, err := os.ReadFile(keyFile)
	if err != nil {
		return "", err
	}
	k := strings.TrimSpace(string(b))
	if k == "" {
		return "", errors.New("key file is empty")
	}
	return k, nil
}

func main() {
	listen := flag.String("listen", env("AV_LISTEN", ":8080"), "listen address")
	upstream := flag.String("upstream", env("AV_UPSTREAM", "https://www.alphavantage.co"), "Alpha Vantage base URL")
	keyFile := flag.String("key-file", env("AV_KEY_FILE", ""), "file holding the API key (or set AV_API_KEY)")
	dir := flag.String("cache-dir", env("AV_CACHE_DIR", "./cache"), "cache directory")
	maxBytes := flag.Int64("max-bytes", int64(envInt("AV_MAX_BYTES", 1<<30)), "cache size cap in bytes")
	staleMax := flag.Duration("stale-max", envDur("AV_STALE_MAX", 168*time.Hour), "how long past expiry an entry may be served on error")
	minInterval := flag.Duration("min-interval", envDur("AV_MIN_INTERVAL", 12*time.Second), "minimum time between upstream calls")
	dailyCap := flag.Int("daily-cap", envInt("AV_DAILY_CAP", 25), "upstream calls per UTC day, 0 = unlimited")
	maxWait := flag.Duration("max-wait", envDur("AV_MAX_WAIT", 15*time.Second), "longest a request waits for an upstream slot")
	penalty := flag.Duration("penalty", envDur("AV_PENALTY", time.Minute), "pause after an upstream rate-limit message")
	retries := flag.Int("retries", envInt("AV_RETRIES", 2), "retries after a network error or 5xx")
	backoff := flag.Duration("retry-backoff", envDur("AV_RETRY_BACKOFF", time.Second), "back-off between retries (multiplied by the attempt)")
	timeout := flag.Duration("timeout", envDur("AV_TIMEOUT", 30*time.Second), "per upstream attempt")
	ttlSpec := flag.String("ttl", env("AV_TTL", ""), "TTL overrides: NAME=duration,... NAME is a function or a class (quote, series, fundamental, economic, default)")
	immutable := flag.Bool("immutable", env("AV_IMMUTABLE", "true") != "false", "cache answers about ended periods (past month, date, quarter) forever")
	flag.Parse()

	key, err := loadKey(*keyFile)
	if err != nil {
		log.Fatal(err)
	}
	ttl, err := parseTTL(*ttlSpec)
	if err != nil {
		log.Fatal(err)
	}
	st, err := store.Open(*dir, *maxBytes, *staleMax, nil)
	if err != nil {
		log.Fatal(err)
	}
	lim := limiter.New(*minInterval, *dailyCap, *maxWait, filepath.Join(*dir, "limiter.json"), nil)
	srv := proxy.New(proxy.Config{
		Upstream: *upstream, APIKey: key, TTL: ttl, Retries: *retries, RetryBackoff: *backoff,
		Timeout: *timeout, Penalty: *penalty, NoImmutable: !*immutable, Log: log.Default(),
	}, st, lim)

	hs := &http.Server{Addr: *listen, Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	log.Printf("avproxy listening on %s, upstream %s, cache %s", *listen, *upstream, *dir)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
