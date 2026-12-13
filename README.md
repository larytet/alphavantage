# alphavantage

Caching proxy for the [Alpha Vantage](https://www.alphavantage.co) API, written in Go with the standard library only. Clients keep calling `/query?function=...` and only change the base URL. The proxy owns the API key, answers repeats from a persistent cache, spaces upstream calls and counts them against a daily cap.

The documents in `doc/` are the starting point: [REQUIREMENTS.md](doc/REQUIREMENTS.md) and [TEST_PLAN.md](doc/TEST_PLAN.md).

## Behaviour

- Cache key is the query without `apikey`, parameters sorted, `function` and symbols upper-cased.
- TTL by function class (override with `AV_TTL`): quote and intraday 1 min, series and indicators 1 h, fundamentals and listings 24 h, economic data 24 h, unknown 5 min.
- Alpha Vantage reports errors and throttling inside HTTP 200 (`Error Message`, `Note`, `Information`). Those are never cached. A rate-limit message also pauses upstream calls for `AV_PENALTY`.
- Answers about ended periods never expire: a past `month` of intraday data, a past `date` of historical options, an old earnings-call `quarter`. They leave the cache only when it is full. Turn off with `AV_IMMUTABLE=false`; `X-Cache-Control: no-cache` refreshes one entry (do that after a split, because split-adjusted intraday data changes).
- `outputsize=compact` (the default) is cut from a fresh `outputsize=full` entry when there is one, so no call is spent (`X-Cache-Derived: full`). Not the other way round.
- On upstream failure or a local limit the proxy serves an expired entry (`X-Cache: STALE`) when it has one, otherwise 502 or 429.
- Upstream calls are spaced by `AV_MIN_INTERVAL` (default 12 s, five a minute) and capped per UTC day by `AV_DAILY_CAP` (default 25, kept across restarts). Identical concurrent requests share one call.
- Response headers: `X-Cache` (HIT, MISS, STALE, BYPASS), `X-Cache-Age`, `X-Cache-Upstream-Calls`. Request header `X-Cache-Control: no-cache | only-if-cached`.
- `/_proxy/healthz`, `/_proxy/stats` (JSON), `/_proxy/metrics` (Prometheus text). The key never appears in logs or answers.

## Run

```sh
go build -o avproxy ./cmd/avproxy
AV_KEY_FILE=~/.config/alphavantage.key ./avproxy -listen :8080 -cache-dir ./cache
curl -i 'http://127.0.0.1:8080/query?function=GLOBAL_QUOTE&symbol=IBM'
```

Every flag has an environment variable (`avproxy -h`): `AV_API_KEY`, `AV_KEY_FILE`, `AV_UPSTREAM`, `AV_CACHE_DIR`, `AV_MAX_BYTES`, `AV_STALE_MAX`, `AV_MIN_INTERVAL`, `AV_DAILY_CAP`, `AV_MAX_WAIT`, `AV_PENALTY`, `AV_RETRIES`, `AV_RETRY_BACKOFF`, `AV_TIMEOUT`, `AV_IMMUTABLE`, `AV_TTL` (for example `quote=30s,OVERVIEW=72h`).

## Test

```sh
go vet ./... && go test -race ./...                       # unit tests, no network
go test -tags=e2e -count=1 -timeout 10m ./e2e/...         # Docker Compose: proxy images + Alpha Vantage emulator, about 1 minute
go test -tags=live -count=1 -v ./live/...                 # one real call, key from ~/.config/alphavantage.key
```

The live test makes exactly one real API call and refuses to run again within 61 seconds (stamp in the user cache directory), so it stays within one call a minute.

## Layout

`cmd/avproxy` server, `internal/policy` key, TTL and response classification, `internal/store` on-disk cache, `internal/limiter` pacing and daily cap, `internal/proxy` handler, `e2e/` Compose suite and emulator, `live/` real-API test.
