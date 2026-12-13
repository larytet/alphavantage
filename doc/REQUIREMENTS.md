# Alpha Vantage caching proxy: system requirements

Scope: a small HTTP service between clients and the Alpha Vantage REST API (`https://www.alphavantage.co/query`). Clients change only the base URL. The proxy owns the API key, answers repeated queries from a persistent cache, and keeps upstream traffic within the plan's rate limits.

## 1. Background facts about the upstream API that drive the design

- One endpoint, `GET /query`, selected by `function=`; everything else is query parameters. The key is the `apikey` query parameter.
- Output is JSON, or CSV when `datatype=csv`.
- Errors and throttling are returned with **HTTP 200** and a JSON body containing one of the keys `Error Message`, `Note` or `Information`. A cache that trusts the status code would cache these. Requirement FR-12 covers this.
- Free plan: 25 requests a day and about 5 a minute (premium plans are higher). Quota is the scarce resource, so saved calls matter more than latency.

## 2. Functional requirements

| ID | Requirement |
|---|---|
| FR-1 | `GET /query` is accepted with the same parameters as Alpha Vantage and returns the same body, content type and status as the upstream would. Other paths return 404 (except FR-20). Other methods return 405. |
| FR-2 | The cache key is the request's parameters without `apikey`, sorted by name, so parameter order does not matter. `function` is matched case-insensitively and `symbol`/`from_symbol`/`to_symbol` are upper-cased (upstream treats them case-insensitively). Upstream defaults are normalised: a missing `outputsize` is `compact`, `datatype=json` is the same as no `datatype`. Different values of any other parameter (`interval`, `outputsize`, `datatype`, `month`, ...) are different keys. |
| FR-21 | **Immutable answers.** A request about a period that has ended is cached without expiry (evicted only by the size cap, FR-13): `TIME_SERIES_INTRADAY` with a `month` before the current UTC month, `HISTORICAL_OPTIONS` with a `date` before today, `EARNINGS_CALL_TRANSCRIPT` for a quarter that ended more than 120 days ago. A configured TTL of 0 still means "do not cache". `X-Cache-Control: no-cache` refreshes such an entry (needed after a split for split-adjusted data). The rule can be turned off (`AV_IMMUTABLE=false`). |
| FR-22 | **Compact from full.** For functions with `outputsize` (TIME_SERIES_INTRADAY, TIME_SERIES_DAILY, TIME_SERIES_DAILY_ADJUSTED, FX_DAILY, FX_INTRADAY; not with `month`), a `compact` request (explicit or the default) that is not cached is answered from a fresh `full` entry of the same series, JSON or CSV, with no upstream call: the newest 100 points in the original order, "Output Size" in the metadata set to "Compact". The result is stored with the lifetime of the full entry and marked `X-Cache-Derived: full` on creation. The reverse is never done. An expired full entry is not a source. |
| FR-3 | A fresh entry is served without any upstream call (`X-Cache: HIT`). A missing or expired entry is fetched upstream, stored if cacheable, and served (`X-Cache: MISS`). |
| FR-4 | Time to live depends on `function`: *quote* (GLOBAL_QUOTE, CURRENCY_EXCHANGE_RATE, REALTIME_*, intraday), *series* (DAILY, WEEKLY, MONTHLY and adjusted variants, FX and crypto series, technical indicators), *fundamental* (OVERVIEW, INCOME_STATEMENT, BALANCE_SHEET, CASH_FLOW, EARNINGS, ETF_PROFILE, calendars, LISTING_STATUS, SYMBOL_SEARCH) and *economic* (REAL_GDP, CPI, treasury yield, commodities, ...). Unknown functions use a default TTL. Each class and each individual function TTL is configurable. |
| FR-5 | The API key is configured on the proxy (environment variable or key file). A client-supplied `apikey` is ignored and never forwarded, stored, logged or exposed. Clients need not send a key. |
| FR-6 | Upstream calls are paced: a minimum interval between calls (configurable, default 12 s = 5 per minute) and a daily cap (configurable, default 25, counted per UTC day and persisted across restarts). |
| FR-7 | When a call would have to wait longer than `max_wait` (default 15 s) or the daily cap is reached, the proxy does not call upstream: it serves a stale entry if one exists (FR-10) and otherwise answers HTTP 429 with an Alpha Vantage style `{"Information": "..."}` body and `Retry-After`. |
| FR-8 | Concurrent identical requests that miss the cache cause exactly one upstream call; all callers get the result. |
| FR-9 | Cache entries are persisted on disk (one file per key, written atomically) and survive a restart. A corrupt file is ignored and refetched, and does not stop the service. |
| FR-10 | Stale-on-error: an expired entry up to `stale_max` old (default 7 days) is served with `X-Cache: STALE` when the upstream is unreachable, answers 5xx, times out, reports a rate limit (`Note`/`Information`) or the local limiter refuses (FR-7). |
| FR-11 | Transient failures (network error, 5xx, timeout) are retried up to `retries` times with back-off. Each attempt counts against the limiter and the daily cap. |
| FR-12 | Bodies that carry `Error Message`, `Note` or `Information` as top-level keys, non-200 responses, empty bodies and malformed JSON (for JSON requests) are **never stored**. They are relayed to the client unless FR-10 can serve a stale entry: `Error Message`, limit messages and other non-200 answers unchanged (`X-Cache: BYPASS`, `X-Upstream-Error: error` or `rate_limit`); an unusable body as HTTP 502 (`X-Upstream-Error: invalid`). A rate-limit body (`Note`, or `Information` mentioning a limit) triggers a back-off of the limiter for `penalty` (default 60 s). |
| FR-13 | The cache has a size cap (`max_bytes`). When exceeded, the entries with the oldest expiry are removed first, and entries that are past `stale_max` are removed at once. |
| FR-14 | `datatype=csv` responses are cached like JSON, with the upstream `Content-Type`. |
| FR-15 | Responses carry `X-Cache` (HIT, MISS, STALE, BYPASS), `X-Cache-Age` (seconds since fetched, for HIT and STALE) and `X-Cache-Upstream-Calls` (calls made for this request). |
| FR-16 | Client requests without `function` get HTTP 400 with an Alpha Vantage style `Error Message`, without calling upstream. |
| FR-17 | `X-Cache-Control: no-cache` from the client forces a refresh (still subject to FR-6 and FR-7); `X-Cache-Control: only-if-cached` never calls upstream and answers 504 on a miss. |
| FR-18 | Request and error counters, hit ratio, upstream calls, daily usage and cache size are available at `/_proxy/stats` (JSON) and `/_proxy/metrics` (Prometheus text). |
| FR-19 | Logs are one line per request (method, function, symbol, cache result, status, duration, upstream calls). The API key never appears in logs, including inside upstream error messages. |
| FR-20 | `/_proxy/healthz` returns 200 when the cache directory is writable. |

## 3. Non-functional requirements

| ID | Requirement |
|---|---|
| NFR-1 | Go standard library only (no third party modules); one static binary; image from `scratch` plus CA certificates. |
| NFR-2 | A hit is answered in under 5 ms at p99 locally for a body up to 1 MB; the hot index is held in memory. |
| NFR-3 | Memory use does not grow with the number of stored entries beyond a small index (key, size, times) per entry. Bodies are read from disk on demand. |
| NFR-4 | Safe under concurrent use (`go test -race` clean). Graceful shutdown on SIGTERM finishes in-flight requests. |
| NFR-5 | The key file and the cache directory are not world-readable (0600 / 0700). The proxy refuses to start without a key. |
| NFR-6 | Configuration by flags with environment-variable fallbacks, so it works unchanged in Docker Compose. |

## 4. Out of scope

Authentication of proxy clients, TLS termination, multiple API keys, cache sharing between instances, web console, OpenTelemetry export, premium WebSocket or MCP endpoints.

## 5. Open assumptions

- The free-plan numbers (25 a day) are defaults only; the real limits come from the user's plan and are set in configuration.
- Alpha Vantage does not document rate-limit bodies exactly. The classifier treats `Note` as a rate limit and `Information` as a rate limit when it contains "rate limit", "requests per", "call frequency" or "premium"; any other `Information` is a generic upstream message and is relayed unchanged.
