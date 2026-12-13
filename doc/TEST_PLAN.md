# Test plan

Levels: **unit** (package tests, fake clock, in-process fake upstream), **e2e** (Docker Compose: proxy container against an Alpha Vantage emulator container), **live** (one call to the real API, rate limited by hand). Each requirement in `REQUIREMENTS.md` maps to at least one test.

## 1. Unit tests (`go test -race ./...`)

| Area | Cases | Req |
|---|---|---|
| Key | parameter order irrelevant; `apikey` excluded; `function` case folded; symbol upper-cased; `interval`/`outputsize`/`datatype` change the key | FR-2, FR-5 |
| TTL policy | each function maps to its class; unknown function gets the default; per-function override wins over class | FR-4 |
| Classifier | `Error Message`, `Note`, `Information` (limit and non-limit) detected; valid JSON with those words only in nested values is not an error; CSV body OK; HTML or empty body invalid | FR-12, FR-14 |
| Store | put/get; expiry; persistence across reopen; corrupt file skipped; atomic write leaves no partial file; size cap evicts oldest expiry; stale entries past `stale_max` removed | FR-9, FR-13 |
| Limiter | min interval spacing; wait beyond `max_wait` refused; daily cap; day rollover; counter persisted; penalty after rate-limit body | FR-6, FR-7, FR-12 |
| Handler | MISS then HIT with one upstream call; TTL expiry refetch; error bodies not cached and relayed; stale served on 5xx, network error, rate-limit body, local limiter refusal; 429 with `Retry-After` when no stale entry; 100 concurrent identical requests give one upstream call; client `apikey` never reaches upstream; missing `function` gives 400; 405/404; `no-cache`, `only-if-cached`; retries on 5xx and each attempt counted; CSV passthrough; response headers | FR-1..FR-3, FR-5..FR-8, FR-10..FR-17 |
| Key defaults | missing `outputsize` = compact, `datatype=json` = none, functions without `outputsize` get none | FR-2 |
| Immutable | month/date/quarter rules at boundaries (current month, today, quarter + 120 days), other functions unaffected; past month stays HIT after 400 days while a running month expires; `no-cache` refreshes; switch off; TTL 0 respected | FR-21 |
| Derive compact | 250 points to newest 100, order and metadata preserved, equals native compact; fewer than 100 kept; bad bodies refused; CSV; handler: served as HIT with `X-Cache-Derived`, no upstream call, stored, not from expired/other symbol/compact-to-full, `no-cache` bypasses | FR-22 |
| Secrecy | key absent from logs and from error text when the upstream is unreachable | FR-5, FR-19 |
| Stats | counters and metrics text reflect traffic | FR-18 |

## 2. E2E with Docker Compose (`e2e/`)

Services: `emulator` (Alpha Vantage look-alike, deterministic data, counts calls, switchable failure modes, checks the key) and `proxy` (real image, rate limit relaxed to 100 ms and short TTLs so the suite runs in seconds). The test (`go test -tags=e2e ./e2e/...`) starts the stack with `docker compose up --build`, talks to the published ports, and tears it down.

| # | Scenario | Req |
|---|---|---|
| E1 | First request is MISS, second HIT; emulator saw exactly 1 call; bodies equal to emulator output | FR-1, FR-3 |
| E2 | Parameter order and case variants hit the same entry; different `interval` is a new entry | FR-2 |
| E3 | Client sends a wrong `apikey`; emulator still sees the proxy's key and answers; client key not visible in emulator log | FR-5 |
| E4 | After the quote TTL (2 s) the next request is MISS again, a daily-series request issued at the same time is still HIT | FR-4 |
| E5 | 50 parallel identical requests: emulator saw 1 call | FR-8 |
| E6 | Emulator in `error` mode: `Error Message` relayed unchanged, `X-Cache: BYPASS`, not cached (after recovery the next request is MISS with real data) | FR-12 |
| E7 | Emulator in `ratelimit` mode after an entry expired: client gets STALE with old data; with nothing cached the relayed `Note`; limiter penalty makes the following request skip upstream | FR-7, FR-10, FR-12 |
| E8 | Emulator in `down`/5xx mode: retries observed (call count), STALE served | FR-10, FR-11 |
| E9 | Pacing: 6 distinct requests in parallel with 100 ms spacing take at least 500 ms and the emulator sees arrival gaps of at least 100 ms | FR-6 |
| E10 | Daily cap of 5: sixth distinct request gets 429 with `Retry-After`; stale still served for known keys; emulator saw 5 calls | FR-6, FR-7 |
| E11 | `docker compose restart proxy`: previously cached entries are HIT, with no new emulator calls; daily counter retained | FR-9, FR-6 |
| E12 | CSV request cached and served as `text/csv` | FR-14 |
| E13 | `/_proxy/stats` and `/_proxy/metrics` match the traffic sent; `/_proxy/healthz` is 200 | FR-18, FR-20 |
| E14 | Proxy container logs contain no key | FR-19 |
| E16 | Past month of intraday still HIT after the 2 s class TTL; the running month MISS again; `no-cache` refreshes | FR-21 |
| E17 | `full` then `compact` (explicit, default, CSV): emulator sees only the two full calls; compact has 100 newest points, `Compact` metadata, `X-Cache-Derived`; compact then full is two calls | FR-22 |
| E15 | Concurrent mix of 200 requests over 10 keys during a TTL boundary: no 5xx, no body corruption, upstream calls at most keys x (windows) | NFR-4 |

## 3. Live test against the real API (`go test -tags=live ./live/...`)

Only one real call per run, and never more than one a minute:

- The key is read from `~/.config/alphavantage.key` (or `$ALPHAVANTAGE_KEY_FILE`) and is never printed.
- The test refuses to run (skips) when the file `~/.cache/alphavantage-proxy/live-last-call` is less than 60 s old, and writes the timestamp before it makes the call.
- The proxy is started in-process with `min_interval = 60s`, `daily_cap = 3`, a temp cache directory.
- Steps: `GLOBAL_QUOTE&symbol=IBM` through the proxy gives MISS with 1 upstream call and a well-formed body (`Global Quote` key, no `Error Message`/`Note`/`Information`); the same request again gives HIT and no further call. Total real calls: 1.
- The test is opt-in (build tag) and is not part of CI.

## 4. Exit criteria

All unit tests pass with `-race`; `go vet` clean; e2e suite passes locally from a clean `docker compose down -v`; the live test passed once; every FR/NFR has a test or a stated manual check (NFR-5, NFR-2 are checked in unit tests with a benchmark and file mode assertions).
