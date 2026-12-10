#!/bin/sh
# Save the licenses of every dependency of webtile-search into licenses/ so release archives can bundle them.
#
# Collects licenses for both the host platform and windows/amd64 (since dependencies such as
# golang.zx2c4.com/wintun are Windows-only). Refuses to run if licenses/ already exists.
set -eu

cd -- "$(dirname -- "$0")/.." || { echo "save-licenses.sh: cannot enter the repository root" >&2; exit 1; }
if ! grep -qxF 'module github.com/webtile-oss/search' go.mod; then
  echo "save-licenses.sh: go.mod does not declare module github.com/webtile-oss/search" >&2
  exit 1
fi
if [ -e licenses ]; then
  echo "licenses/ already exists; move it away and run again" >&2
  exit 1
fi

GO_LICENSES_VERSION=v1.6.0
IGNORE_FLAGS="--ignore github.com/bogdanfinn/tls-client --ignore github.com/bogdanfinn/fhttp"

BIN_DIR=$(mktemp -d) || { echo "save-licenses.sh: mktemp -d failed" >&2; exit 1; }
WIN_DIR=$(mktemp -d) || { echo "save-licenses.sh: mktemp -d failed" >&2; exit 1; }

GOBIN="$BIN_DIR" go install "github.com/google/go-licenses@$GO_LICENSES_VERSION"
GO_LICENSES="$BIN_DIR/go-licenses"

# shellcheck disable=SC2086
"$GO_LICENSES" save ./cmd/webtile-search --save_path=licenses $IGNORE_FLAGS

# shellcheck disable=SC2086
env GOOS=windows GOARCH=amd64 CGO_ENABLED=0 "$GO_LICENSES" save ./cmd/webtile-search --save_path="$WIN_DIR/licenses" $IGNORE_FLAGS

FILE_LIST="$WIN_DIR/files.txt"
find "$WIN_DIR/licenses" -type f > "$FILE_LIST"
while IFS= read -r src; do
  rel=${src#"$WIN_DIR/licenses"/}
  dst="licenses/$rel"
  if [ ! -e "$dst" ]; then
    mkdir -p "$(dirname "$dst")"
    cp "$src" "$dst"
  fi
done < "$FILE_LIST"

echo "save-licenses.sh: licenses saved to licenses/"
