# Metrics

## Overview
The server exposes runtime and quality telemetry at:

- Relative API path: `GET /metrics`
- Full default URL: `GET http://127.0.0.1:8080/api/v1/metrics`

The endpoint returns a JSON snapshot intended for operators and the embedded web UI Metrics tab.

## Endpoint

### Method and path
`GET /metrics`

### Query parameters
- `format` (optional): `json | prom`
  - Default: `json`
  - `prom` returns Prometheus text exposition instead of the JSON snapshot.
- `window` (optional): `1h | 6h | 24h | 48h`
  - Limits the `trends.windows` payload to one window.
- `include` (optional): comma-separated sections
  - Values: `all`, `health`, `jobs`, `api`, `quality`, `insights`, `trends`
  - Example: `include=health,jobs,quality`
- `limit_domains` (optional): integer `1..100`
  - Caps `insights.domains.items`.
- `limit_batches` (optional): integer `1..100`
  - Caps `insights.batches.items`.

### Response codes
- `200`: metrics snapshot JSON or Prometheus text
- `400`: structured error for invalid query params

### Caching behavior
The server caches rendered metrics responses for 1 second per unique query option set.

When `format=prom` is used, JSON-only query params (`window`, `include`, `limit_domains`, `limit_batches`) are ignored.

## Snapshot structure

Top-level fields:
- `schema_version`
- `generated_at`
- `health`
- `jobs`
- `api`
- `quality`
- `insights`
- `trends`

`api` covers both HTTP API surfaces: the admin API under `/api/v1` and the public API under
`/pub/api/v1`. Route labels are the router's matched pattern, prefixed with the mount, so
`api.routes[]` keeps the two surfaces apart (`/api/v1/jobs` vs `/pub/api/v1/jobs`).

`api.proxy` checks the reverse proxy in front of the server:

- `api.proxy.forwarded_headers_stripped_total`: requests that arrived with `X-Forwarded-*` from a
  peer outside `trusted_proxy_cidrs`, whose headers were therefore discarded. Should stay at `0`.
- `api.proxy.rate_limit_keys`: distinct client IPs the public rate limiter is tracking, `0` when it
  is disabled. Stuck at `1` while serving many visitors means they all share one bucket.

`jobs.scheduled_runs` counts cohort scheduler firings by outcome (`submitted`, `skipped_missed`,
`skipped_disabled`, `skipped_active`, `skipped_empty`, `error`). `health.scheduler_enabled` reports
the `scheduler_enabled` setting.

`jobs.testcase_errors` counts testcases that ended on an error or a panic, by testcase name. Such a
testcase does not fail its job: the result contains `TESTCASE_ERROR` and the run continues. Should
stay empty; each count has a `testcase error` line in the server log.

Commonly used fields:
- `health.queue_depth`
- `health.in_flight_jobs`
- `jobs.completed_total`
- `quality.outcomes.success_rate`
- `quality.outcomes.failed_rate`
- `quality.outcomes.failed_total`
- `quality.severity.totals` (`NOTICE`, `WARNING`, `ERROR`, `CRITICAL`)
- `insights.domains.items[]`
- `insights.batches.items[]`
- `trends.windows["1h"|"6h"|"24h"|"48h"]`
- `trends.windows[...].points[].dns_cache_hit_rate` (per-bucket fraction in the `0..1` range)

## Examples

Fetch default snapshot:
```bash
curl -s "http://127.0.0.1:8080/api/v1/metrics" | jq .
```

Fetch Prometheus exposition:
```bash
curl -s "http://127.0.0.1:8080/api/v1/metrics?format=prom"
```

Fetch health/jobs/quality only:
```bash
curl -s "http://127.0.0.1:8080/api/v1/metrics?include=health,jobs,quality" | jq .
```

Fetch 1h trend window with bounded insights:
```bash
curl -s "http://127.0.0.1:8080/api/v1/metrics?window=1h&limit_domains=10&limit_batches=10" | jq .
```

Invalid query example:
```bash
curl -s "http://127.0.0.1:8080/api/v1/metrics?limit_domains=0" | jq .
```

Example error response:
```json
{
  "error": {
    "code": "invalid_limit_domains",
    "message": "limit_domains must be between 1 and 100"
  }
}
```

## Metrics Tab (Embedded UI)

The embedded web UI (`/`) has a **Metrics** tab backed by `GET /api/v1/metrics`.

It provides:
- Top cards for queue/flow/quality signals (queue depth, in-flight, rates, durations, finished/failed totals, severity totals).
- Trend mini-charts for throughput, failures, DNS query rates, and cache hit rate.
- Insight tables for top domains and error-heavy batches.
- Refresh controls (`Refresh metrics`, auto-refresh toggle, trend window, insight limits).
- Loading/empty/error states and retry behavior.

Auto-refresh runs on a 10-second interval while the tab is active.

## Prometheus Format

`GET /api/v1/metrics?format=prom` exposes low-cardinality Prometheus metric families under the
`gonemaster_` prefix.

Included families:
- Server gauges for build info, start time, worker counts, queue paused, queue depth, and in-flight jobs.
- DNS counters for external queries by family, cache lookups by result, and cache evictions.
- Job lifecycle counters and current-status gauges.
- API request counters plus per-route/per-method latency histograms. A method other than `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE` or `OPTIONS` is counted as `OTHER`.
- `gonemaster_forwarded_headers_stripped_total` and the `gonemaster_rate_limit_keys` gauge.
- `gonemaster_scheduled_runs_total{outcome}` and the `gonemaster_scheduler_enabled` gauge.
- `gonemaster_testcase_errors_total{testcase}`.
- Job duration histogram, severity totals, and locale usage totals.

Excluded from Prometheus output:
- Domain and batch insight tables.
- Trend windows / sparkline point data.
- Precomputed ratios and percentiles that Prometheus should derive from counters and histograms.

## References
- API schema: `docs/openapi.yaml`
- Server overview: `docs/server.md`
