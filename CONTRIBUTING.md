# Contributing to Webtile Search (`webtile-search`)

Thank you for contributing to `webtile-search` (part of [Webtile](https://webtile.sh)). The codebase is written in Go under the MIT License and aims to stay small, auditable, and free of unnecessary runtime dependencies.

---

## MIT Licensing Policy

`webtile-search` is licensed under the **MIT License**:

1. **Original code only:** All contributions must be original work. Do **not** copy, translate, or adapt source code from copyleft (`GPL`, `AGPL`, `LGPL`) or proprietary repositories.
2. **Permissive dependencies only:** Every Go module in `go.mod` must use a permissive license (`MIT`, `BSD-2-Clause`, `BSD-3-Clause`, `Apache-2.0`, `ISC`, or `Unlicense`), verified by `make check-licenses`.

---

## Engineering Principles

- **Zero browser or neural weight bloat:** `webtile-search` never bundles Chromium or local ML weights. Full-page browser scraping belongs in `webtile-scrape`, and local workspace LSP intelligence belongs in `webtile-focus`.
- **Zero persistent search history on disk:** Only the bounded ephemeral in-memory LRU cache (and explicit `search_batch` spill files when enabled) holds result data.
- **Cancel everything cleanly:** Every network dial, HTTP request, rate-limiter wait, and daemon call must accept and honor `context.Context`.
- **Honest 3-state verdicts:** Upstream blocks, rate limits, CAPTCHAs, and parse drift must surface in `engines[]` and `status` (`ok`, `partial`, `unavailable`), never disguised as zero results.

---

## Go Standards

- **Go version:** Go 1.27+ (`CGO_ENABLED=0` static builds).
- **Formatting & linting:** All code must pass `gofmt -s -l .`, `go vet ./...`, cross-OS `go vet`, and `golangci-lint run ./...` with `0 issues`.
- **Race detection:** All unit tests must pass under `go test -race ./...` completely offline without touching `/tmp` or real `$HOME` config directories.
- **Logging:** Write logs strictly to `stderr` via `log/slog`; `stdout` is reserved for command output and MCP JSON-RPC frames.

---

## Verification Workflow

Set a scratch `TMPDIR` / `GOTMPDIR` before running checks:

```sh
export TMPDIR=~/.local/state/pi/tmp/webtile-search
export GOTMPDIR=$TMPDIR
mkdir -p "$TMPDIR"

make check
make vet-cross
make check-licenses
govulncheck ./...
sh scripts/install_test.sh
```
