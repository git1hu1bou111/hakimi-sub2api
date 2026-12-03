#!/usr/bin/env bash
set -euo pipefail

# The former installer overwrote the gateway with the unpatched upstream 1.24.1
# binary and rewrote its service/configuration. Keep this entry point fail-closed,
# including on a stopped existing installation. It must perform no host changes.
printf '%s\n' \
    'ERROR: this legacy BEpusdt installer has been retired.' \
    'The upstream 1.24.1 release lacks the payment RPC/lookback fixes.' \
    'Build the pinned patched gateway using deploy/payment/bepusdt/build.sh.' \
    'Follow deploy/payment/README.md for configuration, verification and deployment.' \
    'Nothing was downloaded, installed, overwritten or restarted.' >&2
exit 2
