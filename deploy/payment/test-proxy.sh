#!/bin/sh
set -eu

payment_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
payment_test_dir=$(mktemp -d "${TMPDIR:-/tmp}/payment-proxy-test.XXXXXX")
trap 'rm -rf -- "$payment_test_dir"' EXIT HUP INT TERM

cd "$payment_dir/rpc-proxy"
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v test_rpc_failover.py
# Git does not preserve 0600. Never weaken the runtime permission check to accept
# the checked-in example; validate a private copy instead. This performs no RPCs.
install -m 600 config.example.json "$payment_test_dir/config.json"
python3 -B rpc_failover.py --config "$payment_test_dir/config.json" --check-config
