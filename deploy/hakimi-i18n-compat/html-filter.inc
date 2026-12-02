# Include only in Hakimi's two frontend proxy locations. Preserve their existing headers.
# The exact old module entry makes this a no-op after a normal rebuilt deployment.
proxy_set_header Accept-Encoding "";
proxy_set_header If-None-Match "";
proxy_set_header If-Modified-Since "";
sub_filter_once on;
sub_filter_last_modified off;
sub_filter '<script type="module" crossorigin src="/assets/index-CiYKlgtq.js"></script>' '<script src="/i18n-jit-bootstrap-c49b06a5a5fa.js"></script><script type="module" crossorigin src="/assets/index-CiYKlgtq.js"></script>';
