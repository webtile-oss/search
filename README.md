# Webtile Search (`webtile-search`)

Webtile Search is a single-binary Go search engine and native MCP server for coding and research agents. It pairs zero-key primary-source verticals (GitHub repositories and issues, npm, PyPI, crates.io, pkg.go.dev, OpenAlex, arXiv, Crossref, Hacker News, Wikipedia, Stack Exchange, optional GDELT, and `/llms.txt`) with best-effort web metasearch and optional self-hosted SearXNG or BYOK expansion.

## Install

macOS and Linux:

```sh
curl -fsSL https://webtile.sh/install | sh
```

Windows, in PowerShell 5.1 or 7:

```powershell
irm https://webtile.sh/install.ps1 | iex
```

One installer covers all four Webtile tools (`scrape`, `focus`, `search`, and `track`). It verifies each archive against `checksums.txt`, installs into your user folder (`~/.local/bin`, or `%LOCALAPPDATA%\Programs\webtile`), updates `PATH` once when needed, and runs `webtile-search setup` after asking once.

For non-interactive scripts or agents, pass `--products search --yes` on macOS and Linux (`curl -fsSL https://webtile.sh/install | sh -s -- --products search --yes`), or `& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products search -Yes` on Windows. See [`docs/UNIFIED_INSTALL.md`](docs/UNIFIED_INSTALL.md) for all installer flags.

Or build from source:

```sh
go install github.com/webtile-oss/search/cmd/webtile-search@latest
webtile-search setup
```

<details>
<summary>Other ways to install, and how to update</summary>

| Method | Install | Update |
| --- | --- | --- |
| Homebrew (macOS, Linux) | `brew install webtile-oss/tap/webtile-search` | `brew upgrade webtile-search` |
| Scoop (Windows) | `scoop bucket add webtile-oss https://github.com/webtile-oss/scoop-bucket`<br>`scoop install webtile-oss/webtile-search` | `scoop update webtile-search` |
| Linux packages | `.deb`, `.rpm` or `.apk` from [Releases](https://github.com/webtile-oss/search/releases) | install the newer package |
| Go 1.27 or later | `go install github.com/webtile-oss/search/cmd/webtile-search@latest` | the same command |
| Search-only installer | `curl -fsSL https://raw.githubusercontent.com/webtile-oss/search/main/scripts/install.sh \| sh`<br>`irm https://raw.githubusercontent.com/webtile-oss/search/main/scripts/install.ps1 \| iex` | `webtile-search update` |
| Standalone binary | an archive from [Releases](https://github.com/webtile-oss/search/releases) | `webtile-search update` |

After a package manager install, run `webtile-search setup` to connect your agents.

The Search-only standalone installers place the binary in `~/.local/bin` (or `%LOCALAPPDATA%\Programs\webtile-search` on Windows). Installer options: `VERSION`, `INSTALL_DIR`, and `NO_SETUP=1` override defaults, and `sh -s -- --no-setup` skips setup. The installers refuse to run as root or Administrator unless `ALLOW_ROOT=1` and refuse to overwrite package-managed paths, symlinks, or unrelated binaries unless `FORCE=1`.

</details>

## Connect your agents

```sh
webtile-search setup
```

Setup registers the `webtile-search` MCP server and installs the managed `webtile-search/SKILL.md` across Claude Code, Antigravity, Codex CLI, Grok Build (formerly Cursor, using the `grok` CLI with `~/.cursor/mcp.json` fallback), Pi, and opencode. Use `--harness claude,codex,grok` (both `grok` and `cursor` are accepted) to limit targets, `--dry-run` to preview changes, `--yes` to skip confirmation, and `--undo` to remove what setup added.

Setup and `webtile-search doctor` read what each tool has configured from the tool's own configuration files with a read-only scan: no tool, MCP server or daemon is started to ask, nothing is written while inspecting, and no credential, header or environment value is read. `doctor` reports a registered entry whose command does not exist (`FAIL`), an entry that is switched off, a second install of a tool that shadows the first, a `pi-mcp-adapter` package that makes Pi ignore `mcp.json`, and overlapping search servers or plugins; setup replaces an entry that cannot start (it never re-enables one that you switched off). On macOS, setup registers the absolute path of the binary (for example `/opt/homebrew/bin/webtile-search`), because an app started from the desktop has `PATH=/usr/bin:/bin` and cannot resolve a bare command. For Codex, setup also lists the runtime and data folder variables and the names (never the values) of the search credential variables in the entry's `env_vars`, because Codex starts MCP servers with a scrubbed environment; it honours `CODEX_HOME` for the config and the skill.

Once a day, `webtile-search mcp` asks GitHub Releases whether a newer version is out. When one is, your agent offers you the update, and brings it up again later if you put it off. Nothing is installed unless you agree. Turn the check off with `webtile-search setup --update-check=off` or `WEBTILE_SEARCH_UPDATE_CHECK=off`.

<details>
<summary>Register by hand</summary>

```sh
claude mcp add --scope user webtile-search -- webtile-search mcp
codex mcp add webtile-search -- webtile-search mcp
grok mcp add webtile-search -- webtile-search mcp
pi mcp add webtile-search -- webtile-search mcp
opencode mcp add webtile-search --global -- webtile-search mcp
```

For Grok Build (formerly Cursor) in `~/.cursor/mcp.json` or any JSON-configured MCP client:

```json
{
  "mcpServers": {
    "webtile-search": { "command": "webtile-search", "args": ["mcp"] }
  }
}
```

</details>

## What your agent gets

The MCP server is named `webtile-search` (title Webtile Search) and exposes four tools:

- **`search`**: Rule-routed search across primary-source verticals and web metasearch, returning deduplicated, de-cloaked RRF-ranked results plus honest 3-state verdict (`ok`, `partial`, `unavailable`) and per-engine telemetry (`engines[]`).
- **`search_batch`**: Runs 1 to 10 query objects concurrently (`queries: [{query, ...}]`). Responses exceeding 80,000 characters spill to temporary files under `fullOutputPath` and return compact excerpts inline.
- **`lookup`**: Direct primary-source entity lookup (`package`, `repo`, `paper`, `wiki`, `llms_txt`) without general SERP noise.
- **`engines`**: Reports registered engines, live circuit states, licenses, and read-only availability of sibling tools (`webtile-scrape`, `webtile-focus`, `webtile-track`).

`webtile-search` runs standalone with zero dependency on `webtile-scrape`, `webtile-focus`, or `webtile-track`. Pair it with `webtile-scrape` when you want full-page Markdown or `sitemap.xml` discovery for URLs returned by search, with `webtile-focus` for local workspace LSP intelligence, and with `webtile-track` for local codebase bug-pattern memory.

## From the terminal

```sh
webtile-search search "golang generics"
webtile-search search --vertical papers "10.48550/arXiv.1706.03762"
webtile-search lookup --ecosystem npm package zod
webtile-search engines
webtile-search searxng init
webtile-search serve
webtile-search doctor
webtile-search daemon status   # or: daemon stop
```

## Measured

Measured in-house on Linux (`7.3.6`, 13th Gen Intel Core i5-13500, 20 CPUs) with `go1.27.4` (`CGO_ENABLED=0`, `-trimpath -ldflags "-s -w"`) on 2026-12-12. Binary sizes are `stat -c%s` byte counts across release targets. Daemon memory comes from `/proc/<pid>/status` (`VmRSS`) on `webtile-search serve --listen off` over a Unix socket in isolated XDG directories. Search and batch timings below are offline against a loopback mock SearXNG server (zero live internet latency) plus an in-process `go test -bench` run for multi-engine RRF fusion.

| Workload | Result |
| --- | --- |
| Binary size, stripped, `CGO_ENABLED=0` | `20.3 MB` on `linux/amd64` (`20,336,800` bytes), `18.9 MB` on `linux/arm64` (`18,940,064` bytes), `19.4 MB` on `darwin/arm64` (`19,443,218` bytes), `20.8 MB` on `darwin/amd64` (`20,783,616` bytes), `20.8 MB` on `windows/amd64` (`20,788,736` bytes) |
| Cold MCP stdio `initialize`, `mcp --standalone` (`n=15` runs after 2 warmups) | `4.33 ms` median (`3.80–5.07 ms` range) |
| Idle daemon `VmRSS`, `webtile-search serve --listen off` | `19.8 MiB` (`20,292 KiB`) |
| Warm daemon `VmRSS`, after offline searches, 8- and 10-query batches, and `/v1/engines` | `25.1 MiB` (`25,696 KiB`) |
| Offline mock-server single search, uncached (`POST /v1/search` over Unix socket, 12 hits with DDG redirect unwrapping and dedup to 10, `n=8` within engine burst) | `1.03 ms` median (`0.75–1.94 ms` range) |
| Offline single search, RAM cache hit (`POST /v1/search` over Unix socket, `n=25`) | `0.16 ms` median (`0.11–0.26 ms` range) |
| Offline mock-server concurrent `POST /v1/search/batch` (8 uncached queries within burst; 10 uncached queries with 2 paced at 5 req/s) | `3.76 ms` (8 queries); `402 ms` (10 queries) |
| In-process multi-engine RRF fusion (`BenchmarkFuse`, 4 engines x 15 hits = 60 candidates, `urlnorm` de-cloaking + RRF `k=60` + lexical tie-break, `count=5`) | `119.1 µs/op` median (`116.5–121.2 µs/op`, `106 KiB/op`, `781 allocs/op`) |
| Search history stored on disk | `0 bytes` (ephemeral in-memory LRU cache only; temporary batch spill files above 80,000 chars are reaped after 24 h) |

## Security

- **SSRF protection:** Every outbound request and redirect hop uses atomic single-resolve IP pinning (`PinnedDialer`) with RFC 8305 Happy Eyeballs racing. Private, loopback, link-local, CGNAT, multicast, and cloud metadata addresses are refused. Each engine enforces a fixed host allowlist.
- **Socket-only auto-start on Unix:** Auto-started daemons listen on a `0600` Unix socket (`$XDG_RUNTIME_DIR/webtile/search/daemon.sock`, or the first fallback that fits the 107-byte Linux or 103-byte macOS socket path limit; see `docs/SPEC.md` 3.2). The daemon starts on the first tool call, not when the MCP server starts. When its directory cannot be created (read-only home, sandbox), `mcp` answers in its own process and says so on stderr. A request with a foreign `Origin` gets `403`. Explicit TCP listeners on non-loopback addresses, or loopback listeners with paid BYOK keys configured, require `--auth-token` / `WEBTILE_SEARCH_AUTH_TOKEN`.
- **Optional WireGuard egress:** `--egress wireguard` routes traffic fail-closed through a userspace `wireguard-go` netstack tunnel with per-product keys (`<config>/webtile/search/wg.conf`, `0600`). `webtile-search doctor` warns if a WireGuard key is shared across Webtile tools.
- **Query privacy:** Default logs omit raw queries. `credentials.toml` must be a regular `0600` file (on Windows: not readable by `Everyone`, `Users` or `Authenticated Users`), and `WEBTILE_*` variables are scrubbed from child subprocesses.

A hardened systemd user unit is in [`deploy/webtile-search.service`](deploy/webtile-search.service) and a non-root container build in [`deploy/Dockerfile`](deploy/Dockerfile). Report vulnerabilities as described in [`SECURITY.md`](SECURITY.md).

## Documentation

- [`docs/SPEC.md`](docs/SPEC.md): architecture, engine taxonomy, fusion, 3-state contracts, security, and verification gates
- [`docs/SELF_HOSTING.md`](docs/SELF_HOSTING.md): single-binary and self-hosted SearXNG deployment guide, multi-instance pools, local RSS/Atom feeds, and feature parity
- [`docs/UNIFIED_INSTALL.md`](docs/UNIFIED_INSTALL.md): unified multi-product installer specification
- [`SECURITY.md`](SECURITY.md): security model and vulnerability reporting
- [`CONTRIBUTING.md`](CONTRIBUTING.md): licensing rules, Go standards, and offline test workflow

## License

MIT. See [LICENSE](LICENSE).
