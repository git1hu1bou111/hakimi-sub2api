# Hakimi i18n runtime compatibility

The affected production entry `index-CiYKlgtq.js` loads vue-i18n 9.14.5 with
its JIT compiler disabled. Named parameters consequently appear literally.
The current source lock requires 11.4.16, so rebuilding an unversioned running
backend solely to replace its embedded frontend would risk unrelated changes.

This frontend deployment serves the exact file from
`frontend/public/i18n-jit-bootstrap-c49b06a5a5fa.js` and inserts its synchronous
script immediately after `<head>`, before any module entry. It uses the AST
compiler without `eval`, and keeps the existing CSP. Its SHA-256 is
`c49b06a5a5fa3cb73c76f95776ca6cbefd68916f2b146c10ea921fbb31d4ce79`.

`html-filter.inc` belongs only inside Hakimi's existing `location = /` and
`location /` frontend proxy blocks. Preserve all existing proxy headers.
`static-location.conf` belongs only in Hakimi's shared vhost extension directory.
Serve its target file with world-readable permissions and traversable parents.
Back up the two existing configs, validate in a loopback-only Nginx instance,
then run `nginx -t` and a graceful reload. Do not restart gateway processes.

Verify plain/gzip HTML, conditional GET, CSP, script ordering, static-file hash,
unchanged API authentication, and unchanged backend PIDs and binary hashes.
Rollback removes the two filter includes and restores the backed-up configs,
then validates and gracefully reloads Nginx. Keep the static compatibility file
available to pages already loaded. The filter deliberately does not depend on
the entry hash: the first deployment regressed when a different frontend entry
still using the old i18n runtime replaced it. An existing identical source script
tag is removed from the upstream HTML, so both old and rebuilt pages get one copy.
Verify this with old-entry, changed-entry, and existing-bootstrap HTML fixtures.
Nginx does not reprocess replacement output. Only remove the compatibility filter
after verifying all serving frontends use a build with the fixed runtime.

Future builds additionally verify installed i18n dependency versions and run
the actual emitted runtime's Chinese/English named interpolation without eval.
No statistics, TPS, billing, API forwarding, or 9l9 code is changed.
