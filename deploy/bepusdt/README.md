# Hakimi BEpusdt deployment

This directory contains the existing service and Nginx templates for the
Hakimi USDT-BEP20 payment gateway. The maintained gateway patch, RPC proxy,
build instructions and deployment procedure are in
[deploy/payment](../payment/README.md).

## Security boundary

Never commit any of the following:

- wallet addresses used by production;
- BEpusdt API tokens or Sub2API provider keys;
- administrator credentials;
- `sqlite.db`, backups, SSH keys, or RPC credentials.

Those values must remain in the production database or a secret manager.

## Install

`install.sh` is retired and exits with status 2 without changing the host.
Its former upstream 1.24.1 binary did not include the RPC and historical
lookback fixes; running it on an existing gateway could replace the patched
binary and overwrite service configuration. There is no legacy override.

From the repository root, build the fixed gateway in a new directory:

```sh
sh deploy/payment/bepusdt/build.sh /tmp/bepusdt-payment-build
```

This only fetches the pinned source, applies the maintained patch, runs its
tests and builds the binary. Follow the [deployment guide](../payment/README.md)
to back up the existing installation, configure the RPC proxy, preserve private
payment state and activate the tested binary. Keep the gateway bound to
`127.0.0.1:18080` when using the Nginx template in this directory.

After configuring the wallet and API token, verify locally:

```bash
systemctl is-active bepusdt.service
curl -fsS http://127.0.0.1:18080/ >/dev/null
```

Create a signed test order and confirm that its checkout page contains the
expected network and wallet address. Remove that unpaid test order afterward.

## Publish without stopping Sub2API

1. Back up `/var/lib/bepusdt/sqlite.db` and the current Nginx configuration.
2. Install `pay.biuapi.com.nginx` only after its certificate exists.
3. Run `nginx -t`; do not reload when validation fails.
4. Reload Nginx with `systemctl reload nginx`. Do not restart Sub2API.
5. Point `pay.biuapi.com` to the payment host and verify `/submit.php`, the
   checkout page, order query, callback crediting, and the Sub2API health page.
6. Keep the old DNS value and Nginx backup available for immediate rollback.

The Nginx template keeps BEpusdt private and exposes it only through HTTPS.
