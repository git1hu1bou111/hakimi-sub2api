#!/bin/sh
# Fetch, test and build a separate BEpusdt gateway; never install or start services.
set -eu

payment_patch_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
payment_commit=b321da7bba377f8e4a5eb9809c7fcef8977a51f6
payment_version=v1.24.1-b321da7-payment-rpc-20261203
payment_patch="$payment_patch_dir/patches/b321da7-payment-rpc.patch"

if [ "$#" -ne 1 ] || [ -e "$1" ]; then
    printf '%s\n' 'Usage: sh build.sh /absolute/path/to/a-new-build-directory' >&2
    exit 2
fi
case "$1" in
    /*) payment_build_dir=$1 ;;
    *) printf '%s\n' 'Build directory must be an absolute path.' >&2; exit 2 ;;
esac
command -v git >/dev/null
command -v go >/dev/null
command -v python3 >/dev/null
export GOTOOLCHAIN=go1.27.2
if [ "$(go env GOVERSION)" != go1.27.2 ]; then
    printf '%s\n' 'The pinned Go 1.27.2 toolchain is required.' >&2
    exit 1
fi

mkdir -p "$payment_build_dir"
git init --quiet "$payment_build_dir/source"
git -C "$payment_build_dir/source" fetch --depth=1 \
    https://github.com/v03413/BEpusdt.git "$payment_commit"
git -C "$payment_build_dir/source" checkout --quiet --detach FETCH_HEAD
test "$(git -C "$payment_build_dir/source" rev-parse HEAD)" = "$payment_commit"
git -C "$payment_build_dir/source" apply --check "$payment_patch"
git -C "$payment_build_dir/source" apply "$payment_patch"

cd "$payment_build_dir/source"
go mod download
go mod verify
go test -mod=readonly ./app/task -run '^TestEVM' -count=1
CGO_ENABLED=1 go test -mod=readonly -race ./app/task -run '^TestEVM' -count=1
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build \
    -mod=readonly -trimpath -buildvcs=false \
    -ldflags "-X github.com/v03413/bepusdt/app.Version=$payment_version -s -w -buildid=" \
    -o "$payment_build_dir/bepusdt" ./main
go version -m "$payment_build_dir/bepusdt" > "$payment_build_dir/build-info.txt"
python3 - "$payment_build_dir/bepusdt" "$payment_patch" "$payment_commit" <<'PY'
import hashlib
import pathlib
import sys

binary, patch = map(pathlib.Path, sys.argv[1:3])
lines = [
    "upstream_commit=" + sys.argv[3],
    "patch_sha256=" + hashlib.sha256(patch.read_bytes()).hexdigest(),
    "binary_sha256=" + hashlib.sha256(binary.read_bytes()).hexdigest(),
]
(binary.parent / "checksums.txt").write_text("\n".join(lines) + "\n")
print("Build and tests complete: " + str(binary))
PY
