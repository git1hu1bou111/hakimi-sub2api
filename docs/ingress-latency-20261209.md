# Ingress metadata and model-candidate latency

## Changes

* Move best-effort API-key `last_used_at` writes out of authentication latency.
  Authentication, status, IP rules, quotas, balances, subscriptions, and billing
  remain synchronous where they were synchronous before.
* Lazily start two workers, coalesce pending keys, bound the queue to 1024 jobs
  and the cooldown cache to 16384 keys. A full queue drops only display metadata
  and increments an operations counter; the next request may retry the key.
* Preserve 30-second success debounce, use a 5-second exhausted-write cooldown,
  a 2-second attempt deadline, and at most three attempts with 250/500ms waits.
  Shutdown drains for at most three seconds and then cancels work. A crash may
  lose queued display timestamps, never billing records.
* Keep `last_used_at` and `updated_at` monotonic during out-of-order completion.
  PostgreSQL uses one conditional update. SQLite fixtures use timestamp-aware
  comparison and bounded compare-and-swap to preserve timezone/nanosecond semantics.
* Expose bounded writer counters under the existing operations auth-cache health
  response's `last_used_writes` field.
* Collect top-level `model` and nested `session.model` candidates in one root
  traversal. Preserve duplicate/case-insensitive keys, candidate order, route
  priority, multipart fallback, lenient scanning, and owned result strings.

No migration, authentication policy, rate limit, pricing, or payload validation
rule is changed. Production JSON validity checks must not be replaced with the
candidate scanner.

## Upstream comparison

Reference: `Wei-Shaw/sub2api` main at
`fa5fcab5f0e3f347aaed94ae038a2f7896b4932b` (inspected 2026-12-09).
Its `requestmodel.go` is identical to the fork's pre-change file and still scans
the root twice. Its API-key last-used path also performs the write synchronously.
This patch is based on fork main `a6ed3c55749b1fb2a563199f2e77013da58a45f8`,
preserving its two request-body optimization/release commits.

## Verification scope

Targeted unit/race coverage includes slow writes, concurrent coalescing, debounce,
bounded saturation/retry, cancellation, shutdown/lazy-start races, monotonic SQL,
SQLite mixed timezones and nanoseconds, real authentication/contract fixtures,
5000 seeded candidate differentials, malformed inputs, Unicode fold, deep nesting,
multipart, and result-string ownership. Source rollback is tested on a separate copy.

An isolated PostgreSQL/Redis/mock-upstream experiment compares old and new
authentication while holding a key row lock for two seconds. Old `/v1/models`
latency was 2003.673ms; the first candidate was 11.875ms and eventually persisted
the timestamp. OpenAI and Anthropic SSE both completed with exactly one 32/8-token
usage record per request. These are synthetic tests, not production TTFT claims.

Candidate extraction microbenchmarks show reduced work on large flat requests
(8MiB median 5.887ms to 2.486ms in one run). Nested-session paired samples vary,
including regressions; no per-request or end-to-end improvement is guaranteed.

## Known pre-existing failures

The full six-package baseline is **not green**. Both failures below were also
reproduced independently against the previous production commit `175e7fb`:

1. `TestGeminiCachedContentsPatch_UnsettledChargeHoldsKeyQuotaAndBalance/balance`:
   the test expects a wallet hold at balance 110, while existing code deliberately
   skips wallet reservation at balances >=1. This patch does not change that policy.
2. `TestJSONOptSchemaDifferential`, input `not-json`: the old oracle parses and
   errors, while the existing fast no-op schema sanitizer returns unchanged input.
   HTTP/WS ingress validity checks remain intact; this patch does not change that
   helper contract or remove the failing seed.

Compare the final failure set with this baseline; do not report full-suite success
or silently relax unrelated billing/validation tests to make the suite green.

## Rollout

Start an isolated validation instance first. Verify unchanged migration manifests.
For a temporary shared-database replacement use `SUB2API_ROLLING_OVERLAP=1` to
skip startup deletion of another live process's concurrency slots. It does not
disable other background jobs; audit their overlap separately.

Only switch new ingress after the replacement is healthy. Keep the old process
until its old Nginx workers and established inbound connections have drained.
Application shutdown is only five seconds, so signaling before draining is not
a substitute. Recheck the receiving instance's health/PID and live config hashes
before stopping a drained instance. Rollback uses the same retain-inflight principle.
