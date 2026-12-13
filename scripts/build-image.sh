#!/bin/sh
# Build + push the Takuhai (Go) image with crane — no docker daemon.
#
# The Go app compiles to a single static binary (CGO_ENABLED=0), so unlike the
# old stdlib-Python image we cross-compile per arch and append a layer with the
# binary + the web/ assets staged under /app. Base is alpine (provides
# /etc/ssl/certs for IMAP TLS + DNS); the kubelet supplies resolv.conf at
# runtime.
#
# Usage:
#   TAG=v0.10.0 ./scripts/build-image.sh
#   REGISTRY=ghcr.io REPO=rajkumaar23/takuhai TAG=v0.10.0 ./scripts/build-image.sh
set -eu

TAG="${TAG:?set TAG, e.g. TAG=v0.10.0}"
REGISTRY="${REGISTRY:-ghcr.io}"
REPO="${REPO:-rajkumaar23/takuhai}"
BASE="${BASE:-alpine:3.20}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

command -v crane >/dev/null || { echo "crane not on PATH" >&2; exit 1; }
[ -f "$ROOT/web/index.html" ] || { echo "web/index.html missing" >&2; exit 1; }

arch_digest() {
    # $1 = base image ref, $2 = linux architecture (amd64|arm64)
    crane manifest "$1" | python3 -c "
import json,sys
m=json.load(sys.stdin)
print(next(e['digest'] for e in m['manifests']
           if e['platform']['os']=='linux' and e['platform']['architecture']=='$2'))"
}

TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT

for ARCH in amd64 arm64; do
    echo "==> cross-compile linux/$ARCH"
    ( cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" \
        go build -trimpath -ldflags="-s -w" -o "$TMP/takuhai-$ARCH" ./cmd/takuhai )

    # Layer: /app/takuhai + /app/web
    rm -rf "$TMP/app"; mkdir -p "$TMP/app/web"
    cp "$TMP/takuhai-$ARCH" "$TMP/app/takuhai"
    cp -r "$ROOT/web/." "$TMP/app/web/"
    tar -C "$TMP" -cf "$TMP/layer-$ARCH.tar" app

    if [ "$ARCH" = amd64 ]; then BASE_DIGEST="$(arch_digest "$BASE" amd64)";
    else BASE_DIGEST="$(arch_digest "$BASE" arm64)"; fi

    IMG="$REGISTRY/$REPO:$TAG-$ARCH"
    echo "==> append $IMG (base $BASE@$BASE_DIGEST)"
    crane append -b "$BASE@$BASE_DIGEST" -f "$TMP/layer-$ARCH.tar" -t "$IMG"
    echo "==> mutate $IMG"
    crane mutate "$IMG" \
        --workdir /app \
        --cmd "/app/takuhai,serve" \
        --exposed-ports 8080 \
        --label "org.opencontainers.image.title=takuhai" \
        --label "org.opencontainers.image.version=$TAG" \
        --label "org.opencontainers.image.source=https://github.com/rajkumaar23/takuhai"
done

echo "==> index $REGISTRY/$REPO:$TAG"
crane index append \
    -m "$REGISTRY/$REPO:$TAG-amd64" \
    -m "$REGISTRY/$REPO:$TAG-arm64" \
    -t "$REGISTRY/$REPO:$TAG"

echo "==> digest"
crane digest "$REGISTRY/$REPO:$TAG"
echo "OK: $REGISTRY/$REPO:$TAG"