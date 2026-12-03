# Payment RPC failover

Python standard library; Python >= 3.9. See [the deployment guide](../README.md)
for the separate BEpusdt patch, installation, checks and rollback.

## Files

- rpc_failover.py: loopback-only RPC proxy; /health and POST /<chain>.
- test_rpc_failover.py: offline unit/regression tests using deterministic transport.
- config.example.json: placeholders; copy then replace endpoints with tested providers.
- payment-rpc-failover.service.example: non-root systemd service example.

## Local checks

From this directory, run the offline tests:

```sh
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v test_rpc_failover.py
```

Validate a private configuration copy without network access:

```sh
install -m 600 config.example.json /private/path/config.json
python3 -B rpc_failover.py --config /private/path/config.json --check-config
```

Run with an actual, configured server-side file:

```sh
python3 -B rpc_failover.py --config /etc/payment-rpc-failover/config.json
```

Create the private parent directory first. Git does not preserve mode 0600;
the checked-in example is deliberately not a runtime configuration.
Configuration file must have mode 0600 and be owned/readable by the service user.
Each chain needs its canonical numeric chain_id (BSC 56, Ethereum 1, Polygon 137)
and HTTPS endpoint objects {name,url}. Do not store credentials in endpoint names.
Provider URLs and RPC params are never logged or returned by /health.
The listener refuses non-loopback addresses. No wallet keys are needed or accepted.

The service prewarms chainId checks before accepting requests. Endpoint chainId is
rechecked after 5 minutes when next used; wrong-chain endpoints stay disabled until
restart. Primary failures move traffic to a healthy sticky backup. 429, HTTP error,
transport error, incomplete/malformed JSON-RPC responses trigger exponential endpoint
cooldown. Monthly-capacity errors use max_cooldown_seconds. Retry-After is bounded.
Complete, ID-matched JSON-RPC errors -32601/-32602 are returned as explicit HTTP400
errors without provider cooldown or chain backoff, unless they indicate rate/quota
exhaustion. Only the rejected response waits up to 0.5 seconds within its original
deadline to slow legacy immediate-retry loops; normal requests do not wait. These
are rejected requests, never empty successful scans. Internally
generated chainId checks must still succeed before a provider can be trusted.
If every usable provider is unavailable, requests wait up to 1.5 seconds and return
HTTP503 with explicit JSON-RPC errors; no empty success is fabricated. Maximum two
providers are attempted by default. Common budget is 4.2 seconds and network socket
timeout is 1.5 seconds, chosen for BEPusdt's 5-second batch-call timeout. A bounded set of daemon transport threads enforces wall-clock call deadlines even
if a provider stalls in DNS, headers or response streaming. Late results are ignored;
each configured endpoint has at most four transport workers. If a timed-out worker
has not finished, that endpoint cannot start another transport until it completes.
Transport capacity is isolated per endpoint, so a bad node cannot consume its healthy
backup's capacity. Configuration is limited to 16 endpoints (64 transport workers).
There is no unbounded request queue. Listener saturation closes the connection
without a response so legacy scanners take their explicit transport-error retry path,
instead of mistaking an empty HTTP error body for no transfers.

Only these read methods are accepted:
  eth_chainId, eth_blockNumber, eth_getBlockByNumber, eth_getLogs,
  eth_getTransactionReceipt, eth_call
Notifications (no id), oversized bodies/batches, duplicate batch ids, and writes
are rejected. Valid success responses and deterministic eth_call reverts are passed unchanged, including response
array ordering. Receipt null is allowed for genuinely pending/unknown transactions;
null block results and missing/invalid log arrays fail over instead of looking empty.

## Optional BEpusdt token-log optimization

  chains.<chain>.log_contracts: ["0x...", ...]
Default [] DISABLES this feature. When configured, only eth_getLogs requests whose
filter has NO address key receive address=<this exact contract array>. Existing
address filters are untouched. Topics, recipient filters, block ranges, batch ids,
other RPC methods and native-coin calls remain unchanged. This enables public RPCs
that reject whole-chain Transfer queries and reduces scanning load. Include ALL
registered/accepted token contracts on that chain, not just the currently popular
coin. Adding a new token to the gateway requires updating this list and restarting
this proxy. /health exposes whether filtering is enabled and the number of contracts.

## Production activation order (root operator)

1. Back up existing gateway RPC config and save a rollback plan.
2. Configure endpoints, confirm their chainId and read methods/log support.
3. Start this service; inspect /health and probe representative real blocks/receipts.
4. Only then point gateway's relevant rpc_endpoint_* values to local chain routes.
   Gateway may cache these values; use its supported reload/restart path as needed.
5. Observe actual scanning and native signed callback completion, including failed
   and recovered RPC paths. Do not directly alter balances during this deployment.

This component restores RPC resilience; it does NOT change the gateway's matching,
confirmation, accounting or one-time historical lookback implementation. It cannot
provide blockchain availability if all configured independent providers are down.
