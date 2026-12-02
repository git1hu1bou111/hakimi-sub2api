# Include only in Hakimi's two frontend proxy locations. Preserve their existing headers.
# Match the stable HTML head, so replacing the frontend entry cannot disable the fix.
proxy_set_header Accept-Encoding "";
proxy_set_header If-None-Match "";
proxy_set_header If-Modified-Since "";
sub_filter_once on;
sub_filter_last_modified off;
sub_filter '<head>' '<head><script src="/i18n-jit-bootstrap-c49b06a5a5fa.js"></script>';
# Nginx scans original upstream bytes, not its replacement output. Remove an
# existing source tag to keep one copy; the script is also safe if executed twice.
sub_filter '<script src="/i18n-jit-bootstrap-c49b06a5a5fa.js"></script>' '';
