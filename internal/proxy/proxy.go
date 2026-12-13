// Package proxy is the HTTP handler: cache lookup, paced upstream fetch,
// stale-on-error and the admin endpoints.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/larytet/alphavantage/internal/limiter"
	"github.com/larytet/alphavantage/internal/policy"
	"github.com/larytet/alphavantage/internal/store"
)

// Config of a Server.
type Config struct {
	Upstream     string // base URL, e.g. https://www.alphavantage.co
	APIKey       string
	TTL          map[string]time.Duration // upper-case function or class name -> lifetime
	Retries      int
	RetryBackoff time.Duration
	Timeout      time.Duration // per upstream attempt
	Penalty      time.Duration // pause after an upstream rate-limit message
	NoImmutable  bool          // true: past-period answers get the normal TTL instead of never expiring
	Log          *log.Logger
	Now          func() time.Time
	Client       *http.Client
}

type failKind int

const (
	failNone        failKind = iota
	failLimited              // refused by the local limiter
	failRateLimit            // upstream said "Note"/"Information" about limits
	failUpstreamErr          // upstream error to relay as is
	failUnavailable          // network error, timeout, 5xx
	failInvalid              // 200 with an unusable body
)

type result struct {
	entry      *store.Entry
	cached     bool // answered from the store by the flight leader
	calls      int
	kind       failKind
	status     int
	body       []byte
	ct         string
	retryAfter time.Duration
	msg        string
}

type flight struct {
	done chan struct{}
	res  result
}

// Server implements http.Handler.
type Server struct {
	cfg Config
	st  *store.Store
	lim *limiter.Limiter

	fmu     sync.Mutex
	flights map[string]*flight

	requests, hit, miss, stale, bypass atomic.Int64
	upstreamCalls, upstreamErrors      atomic.Int64
	refused, clientErrors, derived     atomic.Int64
}

// New returns a Server. Missing optional settings get defaults.
func New(cfg Config, st *store.Store, lim *limiter.Limiter) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = log.New(io.Discard, "", 0)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	cfg.Upstream = strings.TrimRight(cfg.Upstream, "/")
	return &Server{cfg: cfg, st: st, lim: lim, flights: map[string]*flight{}}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/query":
		s.query(w, r)
	case "/_proxy/healthz":
		if err := s.st.Writable(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	case "/_proxy/stats":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.statsMap())
	case "/_proxy/metrics":
		s.metrics(w)
	default:
		http.NotFound(w, r)
	}
}

func jsonMsg(key, msg string) []byte {
	b, _ := json.Marshal(map[string]string{key: msg})
	return b
}

func (s *Server) reply(w http.ResponseWriter, status int, ct string, body []byte, h map[string]string) {
	for k, v := range h {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

func (s *Server) query(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.requests.Add(1)
	key, norm, fn := policy.Key(r.URL.Query())
	if fn == "" {
		s.clientErrors.Add(1)
		s.reply(w, 400, "application/json", jsonMsg("Error Message", "the parameter function is missing"), map[string]string{"X-Cache": "BYPASS"})
		s.bypass.Add(1)
		return
	}
	symbol := norm.Get("symbol")
	cc := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Cache-Control")))
	e, have := s.st.Get(key)
	fresh := have && s.cfg.Now().Before(e.Expires)
	if !fresh && cc != "no-cache" {
		if d, ok := s.deriveCompact(key, norm, fn); ok {
			e, have, fresh = d, true, true
			w.Header().Set("X-Cache-Derived", "full")
		}
	}

	var cacheResult string
	var calls int
	switch {
	case fresh && cc != "no-cache":
		s.serve(w, e, "HIT", 0)
		cacheResult = "HIT"
	case cc == "only-if-cached":
		if have {
			s.serve(w, e, "STALE", 0)
			cacheResult = "STALE"
		} else {
			s.reply(w, 504, "application/json", jsonMsg("Error Message", "not in cache"), map[string]string{"X-Cache": "BYPASS"})
			cacheResult = "BYPASS"
		}
	default:
		res := s.fetchShared(key, norm, fn, cc == "no-cache")
		calls = res.calls
		cacheResult = s.finish(w, res, e, have)
	}
	switch cacheResult {
	case "HIT":
		s.hit.Add(1)
	case "MISS":
		s.miss.Add(1)
	case "STALE":
		s.stale.Add(1)
	default:
		s.bypass.Add(1)
	}
	s.cfg.Log.Printf("%s function=%s symbol=%s cache=%s upstream_calls=%d dur=%s", r.Method, fn, symbol, cacheResult, calls, time.Since(start).Round(time.Millisecond))
}

// finish writes the answer for a finished flight and returns the cache label.
func (s *Server) finish(w http.ResponseWriter, res result, old store.Entry, haveOld bool) string {
	if res.kind == failNone {
		if res.cached {
			s.serve(w, *res.entry, "HIT", res.calls)
			return "HIT"
		}
		s.serve(w, *res.entry, "MISS", res.calls)
		return "MISS"
	}
	if haveOld && res.kind != failUpstreamErr {
		s.serve(w, old, "STALE", res.calls)
		return "STALE"
	}
	h := map[string]string{"X-Cache": "BYPASS", "X-Cache-Upstream-Calls": strconv.Itoa(res.calls)}
	switch res.kind {
	case failLimited:
		s.refused.Add(1)
		h["Retry-After"] = strconv.Itoa(int(math.Ceil(res.retryAfter.Seconds())))
		s.reply(w, 429, "application/json", jsonMsg("Information", "proxy: "+res.msg), h)
	case failRateLimit:
		h["X-Upstream-Error"] = "rate_limit"
		s.reply(w, res.status, res.ct, res.body, h)
	case failUpstreamErr:
		h["X-Upstream-Error"] = "error"
		s.reply(w, res.status, res.ct, res.body, h)
	case failInvalid:
		h["X-Upstream-Error"] = "invalid"
		s.reply(w, 502, "application/json", jsonMsg("Error Message", "proxy: upstream returned an unusable response"), h)
	default:
		h["X-Upstream-Error"] = "unavailable"
		s.reply(w, 502, "application/json", jsonMsg("Error Message", "proxy: upstream unavailable: "+res.msg), h)
	}
	return "BYPASS"
}

func (s *Server) serve(w http.ResponseWriter, e store.Entry, label string, calls int) {
	age := int(s.cfg.Now().Sub(e.Fetched).Seconds())
	h := map[string]string{"X-Cache": label, "X-Cache-Upstream-Calls": strconv.Itoa(calls)}
	if label != "MISS" {
		h["X-Cache-Age"] = strconv.Itoa(max(age, 0))
	}
	ct := e.ContentType
	if ct == "" {
		ct = "application/json"
	}
	s.reply(w, 200, ct, e.Body, h)
}

// fetchShared lets concurrent identical requests share one upstream fetch.
func (s *Server) fetchShared(key string, norm url.Values, fn string, force bool) result {
	fk := key
	if force {
		fk += "\x00force"
	}
	s.fmu.Lock()
	if f, ok := s.flights[fk]; ok {
		s.fmu.Unlock()
		<-f.done
		return f.res
	}
	f := &flight{done: make(chan struct{})}
	s.flights[fk] = f
	s.fmu.Unlock()
	f.res = s.lead(key, norm, fn, force)
	s.fmu.Lock()
	delete(s.flights, fk)
	s.fmu.Unlock()
	close(f.done)
	return f.res
}

func (s *Server) lead(key string, norm url.Values, fn string, force bool) result {
	if !force {
		if e, ok := s.st.Get(key); ok && s.cfg.Now().Before(e.Expires) {
			return result{entry: &e, cached: true}
		}
	}
	var res result
	for attempt := 0; attempt <= s.cfg.Retries; attempt++ {
		if attempt > 0 {
			time.Sleep(s.cfg.RetryBackoff * time.Duration(attempt))
		}
		if err := s.lim.Reserve(context.Background()); err != nil {
			var le *limiter.LimitError
			if errors.As(err, &le) {
				res.kind, res.retryAfter, res.msg = failLimited, le.RetryAfter, le.Error()
			} else {
				res.kind, res.msg = failUnavailable, err.Error()
			}
			return res
		}
		res.calls++
		s.upstreamCalls.Add(1)
		status, ct, body, err := s.call(norm)
		if err != nil || status >= 500 {
			s.upstreamErrors.Add(1)
			res.kind, res.msg = failUnavailable, s.redact(fmt.Sprint(err))
			if err == nil {
				res.msg = "status " + strconv.Itoa(status)
			}
			continue // retry
		}
		res.status, res.ct, res.body = status, ct, body
		if status != 200 {
			s.upstreamErrors.Add(1)
			res.kind = failUpstreamErr
			return res
		}
		switch policy.Classify(body) {
		case policy.OK:
			now := s.cfg.Now()
			ttl := policy.TTL(fn, s.cfg.TTL)
			if ttl > 0 && !s.cfg.NoImmutable && policy.Immutable(fn, norm, now) {
				ttl = policy.Forever
			}
			e := store.Entry{Key: key, Fetched: now, Expires: now.Add(ttl), ContentType: ct, Body: body}
			if ttl > 0 {
				if err := s.st.Put(e); err != nil {
					s.cfg.Log.Printf("cache write failed: %v", s.redact(err.Error()))
				}
			}
			res.kind, res.entry = failNone, &e
		case policy.RateLimit:
			s.upstreamErrors.Add(1)
			s.lim.Penalize(s.cfg.Penalty)
			res.kind = failRateLimit
		case policy.Error:
			s.upstreamErrors.Add(1)
			res.kind = failUpstreamErr
		default:
			s.upstreamErrors.Add(1)
			res.kind = failInvalid
		}
		return res
	}
	return res
}

// deriveCompact answers an outputsize=compact request from a fresh outputsize=full
// entry of the same series, without an upstream call. The derived answer is stored
// with the lifetime of the full one.
func (s *Server) deriveCompact(key string, norm url.Values, fn string) (store.Entry, bool) {
	if !policy.CanDeriveCompact(fn, norm) {
		return store.Entry{}, false
	}
	fullNorm := url.Values{}
	for k, v := range norm {
		fullNorm[k] = v
	}
	fullNorm.Set("outputsize", "full")
	full, ok := s.st.Get(fullNorm.Encode())
	if !ok || !s.cfg.Now().Before(full.Expires) {
		return store.Entry{}, false
	}
	body, ok := policy.DeriveCompact(full.Body)
	if !ok {
		return store.Entry{}, false
	}
	d := store.Entry{Key: key, Fetched: full.Fetched, Expires: full.Expires, ContentType: full.ContentType, Body: body}
	if err := s.st.Put(d); err != nil {
		s.cfg.Log.Printf("cache write failed: %v", s.redact(err.Error()))
	}
	s.derived.Add(1)
	return d, true
}

func (s *Server) call(norm url.Values) (int, string, []byte, error) {
	q := url.Values{}
	for k, v := range norm {
		q[k] = v
	}
	q.Set("apikey", s.cfg.APIKey)
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.Upstream+"/query?"+q.Encode(), nil)
	if err != nil {
		return 0, "", nil, errors.New("bad upstream URL")
	}
	req.Header.Set("User-Agent", "avproxy")
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL holds the API key
		}
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return 0, "", nil, err
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), body, nil
}

func (s *Server) redact(msg string) string {
	if s.cfg.APIKey == "" {
		return msg
	}
	return strings.ReplaceAll(msg, s.cfg.APIKey, "***")
}

func (s *Server) statsMap() map[string]any {
	n, b := s.st.Stats()
	used, cap := s.lim.Usage()
	req := s.requests.Load()
	ratio := 0.0
	if req > 0 {
		ratio = float64(s.hit.Load()) / float64(req)
	}
	return map[string]any{
		"requests": req, "hit": s.hit.Load(), "miss": s.miss.Load(), "stale": s.stale.Load(), "bypass": s.bypass.Load(),
		"hit_ratio": ratio, "upstream_calls": s.upstreamCalls.Load(), "upstream_errors": s.upstreamErrors.Load(),
		"limiter_refused": s.refused.Load(), "derived": s.derived.Load(), "client_errors": s.clientErrors.Load(),
		"cache_entries": n, "cache_bytes": b, "daily_used": used, "daily_cap": cap,
	}
}

func (s *Server) metrics(w http.ResponseWriter) {
	m := s.statsMap()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE avproxy_requests_total counter\n")
	for _, c := range []string{"hit", "miss", "stale", "bypass"} {
		fmt.Fprintf(w, "avproxy_requests_total{cache=%q} %d\n", strings.ToUpper(c), m[c])
	}
	for _, k := range []string{"upstream_calls", "upstream_errors", "limiter_refused", "client_errors", "derived"} {
		fmt.Fprintf(w, "# TYPE avproxy_%s_total counter\navproxy_%s_total %d\n", k, k, m[k])
	}
	for _, k := range []string{"cache_entries", "cache_bytes", "daily_used", "daily_cap"} {
		fmt.Fprintf(w, "# TYPE avproxy_%s gauge\navproxy_%s %d\n", k, k, m[k])
	}
}
