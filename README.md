# Webtile Search (`webtile-search`)

Webtile Search is a single-binary Go search engine and native MCP server for coding and research agents. It pairs zero-key primary-source verticals (GitHub repositories and issues, npm, PyPI, crates.io, pkg.go.dev, OpenAlex, arXiv, Crossref, Hacker News, Wikipedia, Stack Exchange, optional GDELT, and `/llms.txt`) with best-effort web metasearch and optional self-hosted SearXNG or BYOK expansion.

Pre-release: version 0.1.0 is not published yet. Until it is, build from source with Go 1.27 or later (below).

## Install

macOS and Linux (unified Webtile installer):

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --products search
```

Or standalone:

```sh
curl -fsSL https://raw.githubusercontent.com/webtile-oss/search/main/scripts/install.sh | sh
```

Windows, in PowerShell 5.1 or 7:

```powershell
irm https://raw.githubusercontent.com/webtile-oss/search/main/scripts/install.ps1 | iex
```

Both installers verify the archive against `checksums.txt`, place the binary in `~/.local/bin` (or `%LOCALAPPDATA%\Programs\webtile-search`), and run `webtile-search setup`.

Until 0.1.0 ships, build from source:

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
| Standalone binary | an archive from [Releases](https://github.com/webtile-oss/search/releases) | `webtile-search update` |

After a package manager install, run `webtile-search setup` to connect your agents.

Installer options: `VERSION`, `INSTALL_DIR`, and `NO_SETUP=1` override defaults, and `sh -s -- --no-setup` skips setup. The installers refuse to run as root or Administrator unless `ALLOW_ROOT=1` and refuse to overwrite package-managed paths, symlinks, or unrelated binaries unless `FORCE=1`.

</details>

## Connect your agents

```sh
webtile-search setup
```

Setup registers the `webtile-search` MCP server and installs the managed `webtile-search/SKILL.md` across Claude Code, Codex CLI, Cursor (`~/.cursor/mcp.json`), Pi, and opencode. Use `--harness claude,codex` to limit targets, `--dry-run` to preview changes, `--yes` to skip confirmation, and `--undo` to remove what setup added.

Daily release checks are **off** by default. `webtile-search setup --yes` keeps them off. Turn them on only explicitly with `--update-check=on`, or by answering `y` at the interactive prompt. Disable anytime with `webtile-search setup --update-check=off` or `WEBTILE_SEARCH_UPDATE_CHECK=off`.

<details>
<summary>Register by hand</summary>

```sh
claude mcp add --scope user webtile-search -- webtile-search mcp
codex mcp add webtile-search -- webtile-search mcp
pi mcp add webtile-search -- webtile-search mcp
opencode mcp add webtile-search --global -- webtile-search mcp
```

For Cursor or any JSON-configured MCP client:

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
- **`engines`**: Reports registered engines, live circuit states, licenses, and read-only availability of sibling tools (`webtile-scrape`, `webtile-focus`).

`webtile-search` runs standalone with zero dependency on `webtile-scrape` or `webtile-focus`. When you want full-page Markdown or `sitemap.xml` discovery for URLs returned by search, pair it with `webtile-scrape`. When you want local workspace LSP intelligence, pair it with `webtile-focus`.

## From the terminal

```sh
webtile-search search "golang generics"
webtile-search search --vertical papers "10.48550/arXiv.1706.03762"
webtile-search lookup --ecosystem npm package zod
webtile-search engines
webtile-search serve
webtile-search doctor
```

## Security

- **SSRF protection:** Every outbound request and redirect hop uses atomic single-resolve IP pinning (`PinnedDialer`) with RFC 8305 Happy Eyeballs racing. Private, loopback, link-local, CGNAT, multicast, and cloud metadata addresses are refused. Each engine enforces a fixed host allowlist.
- **Socket-only auto-start on Unix:** Auto-started daemons listen on a `0600` Unix socket (`$XDG_RUNTIME_DIR/webtile/search/daemon.sock`). Explicit TCP listeners on non-loopback addresses, or loopback listeners with paid BYOK keys configured, require `--auth-token` / `WEBTILE_SEARCH_AUTH_TOKEN`.
- **Optional WireGuard egress:** `--egress wireguard` routes traffic fail-closed through a userspace `wireguard-go` netstack tunnel with per-product keys (`<config>/webtile/search/wg.conf`, `0600`). `webtile-search doctor` warns if a WireGuard key is shared across Webtile tools.
- **Query privacy:** Default logs omit raw queries. `credentials.toml` must be a regular `0600` file, and `WEBTILE_*` variables are scrubbed from child subprocesses.

A hardened systemd user unit is in [`deploy/webtile-search.service`](deploy/webtile-search.service) and a non-root container build in [`deploy/Dockerfile`](deploy/Dockerfile). Report vulnerabilities as described in [`SECURITY.md`](SECURITY.md).

## Documentation

- [`docs/SPEC.md`](docs/SPEC.md): architecture, engine taxonomy, fusion, 3-state contracts, security, and verification gates
- [`docs/UNIFIED_INSTALL.md`](docs/UNIFIED_INSTALL.md): unified multi-product installer specification and launch prerequisites
- [`SECURITY.md`](SECURITY.md): security model and vulnerability reporting
- [`CONTRIBUTING.md`](CONTRIBUTING.md): licensing rules, Go standards, and offline test workflow

## License

MIT. See [LICENSE](LICENSE).
