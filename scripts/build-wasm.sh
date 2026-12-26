#!/usr/bin/env bash
# Builds the browser (WebAssembly) version of Jetris into dist/web/: the game,
# Go's JS shim, the pages of web/ with the version stamped in, the icons and the
# screenshot. The release workflow publishes it at https://jetris.net/ and
# attaches it to the release.
#
# To try it, serve the directory (a browser cannot load wasm from file://), e.g.
#   python3 -m http.server -d dist/web 8080
# The NATS server must have a websocket {} listener; ?server=ws://host:port
# preselects one.
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
OUT=dist/web
mkdir -p "$OUT"

GOOS=js GOARCH=wasm go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$OUT/jetris.wasm" ./cmd/jetris
# Not cp: the toolchain's copy is read-only, and the next build could not
# overwrite it.
install -m 0644 "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$OUT/"
install -m 0644 Jetris-screenshot-1.png "$OUT/screenshot.png"
install -m 0644 web/touchtest.html "$OUT/"
install -m 0644 web/favicon.ico web/apple-touch-icon.png "$OUT/"

# The size is for the progress bar: Content-Length is the gzipped one.
size=$(wc -c < "$OUT/jetris.wasm" | tr -d ' ')
sed -e "s|__JETRIS_VERSION__|$VERSION|g" -e "s|__JETRIS_WASM_SIZE__|$size|g" web/index.html > "$OUT/index.html"
chmod 0644 "$OUT/index.html"
sed -e "s|__JETRIS_VERSION__|$VERSION|g" web/join.html > "$OUT/join.html"
chmod 0644 "$OUT/join.html"

# The desktop binary embeds this copy, to serve it in LAN party mode.
EMBED=internal/webdist/dist
mkdir -p "$EMBED"
find "$EMBED" -mindepth 1 -not -name .gitkeep -delete
cp "$OUT"/* "$EMBED/"

ls -lh "$OUT"
