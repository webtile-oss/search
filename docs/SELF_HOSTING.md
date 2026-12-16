# Self-Hosting Webtile Search

Webtile Search runs without paid search API keys in two self-hosted profiles:

- **Profile 1 (Pure Single Binary):** Zero containers and zero API keys. Combines Tier-A primary-source vertical APIs (GitHub, npm, PyPI, crates.io, pkg.go.dev, OpenAlex, arXiv, Crossref, Hacker News, Wikinews, Wikipedia, Stack Exchange, `/llms.txt`, and local RSS/Atom `feeds.toml` packs) with best-effort keyless web metasearch, cross-tier degraded-web rescue, soft tail cutoffs, and progressive anti-bot cooldowns.
- **Profile 2 (Brave-Grade Self-Hosted Stack):** Adds one or more local, LAN, or Tailscale SearXNG containers bootstrapped with `webtile-search searxng init`. Multi-engine upstream consensus, normalized timestamps, infobox entity summaries, and bounded freshness fusion bring full general-web and news recall alongside Tier-A primary sources.

---

## Profile 1: Pure Single Binary (Zero Containers)

Install the binary and register it with your coding agents:

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --products search --yes
webtile-search doctor
```

Profile 1 requires no background containers or API keys:

- **Auto-started Unix socket daemon:** On macOS and Linux, the first search or MCP tool call starts a local daemon listening only on a `0600` Unix socket (`$XDG_RUNTIME_DIR/webtile/search/daemon.sock`) with an in-memory LRU cache and zero query history on disk.
- **Degraded-web resilience:** When keyless web metasearch hits temporary rate limits or anti-bot challenges, progressive circuit cooldowns prevent storm amplification and bounded Tier-A rescue fanout preserves results for developer, documentation, and news queries.
- **Standalone inspection:** Run `webtile-search engines --standalone` or `webtile-search search --standalone "golang generics"` whenever you want an isolated one-shot run without attaching to a shared daemon.
- **Hardened host service:** A ready-to-use systemd user unit lives in [`deploy/webtile-search.service`](../deploy/webtile-search.service) and a non-root container build in [`deploy/Dockerfile`](../deploy/Dockerfile).

---

## Profile 2: Brave-Grade Self-Hosted Stack (SearXNG)

### 1. Bootstrap a hardened local SearXNG bundle

Generate a loopback-only `compose.yml` and a `0600` `searxng/settings.yml` with a unique 32-byte `crypto/rand` secret key and JSON API enabled:

```sh
webtile-search searxng init
```

Options:

| Flag | Default | Description |
| --- | --- | --- |
| `--dir <path>` | `<configDir>/webtile/search/searxng` | Output directory for `compose.yml` and `searxng/settings.yml` |
| `--port <port>` | `8888` | Loopback host port (`127.0.0.1:<port>:8080`) |
| `--with-valkey` | `false` | Adds an internal Valkey 8 sidecar and enables SearXNG's built-in rate limiter |
| `--force` | `false` | Overwrite existing `compose.yml` and `searxng/settings.yml` (refuses by default) |
| `--json` | `false` | Emit structured JSON output (never includes `secret_key`) |

What `searxng init` configures out of the box:

- **Loopback-only publish:** Binds strictly to `127.0.0.1:<port>:8080` so SearXNG is never exposed to the public network.
- **Hardened container defaults:** `cap_drop: [ALL]` with the minimal capabilities required by SearXNG's Granian entrypoint (`CHOWN`, `SETGID`, `SETUID`, `DAC_OVERRIDE`), `no-new-privileges:true`, a dedicated `searxng-cache:/var/cache/searxng` volume, and capped JSON log files.
- **Anti-bot-resilient engine mix:** Enables reliable general, news, and IT upstreams (`brave`, `bing`, `duckduckgo`, `qwant`, `wikipedia`, `wikidata`, `bing news`, `brave.news`, `qwant news`, `wikinews`, `github`, `stackoverflow`, `hackernews`) while disabling upstreams prone to aggressive automated CAPTCHAs or opaque redirect URLs (`google`, `startpage`, `google news`).
- **Tuned timeouts and suspension windows:** `request_timeout: 3.5`, `max_request_timeout: 6.0`, `formats: [html, json]`, and bounded upstream suspension timers so one slow upstream cannot stall a query.

### 2. Start SearXNG with Docker or Podman

```sh
# Docker
docker compose -f ~/.config/webtile/search/searxng/compose.yml up -d

# Podman
podman compose -f ~/.config/webtile/search/searxng/compose.yml up -d
```

### 3. Connect Webtile Search (Single Instance or Multi-Instance Pool)

**Single local instance (environment variable):**

```sh
export WEBTILE_SEARCH_SEARXNG_URL=http://127.0.0.1:8888
webtile-search doctor
```

**Multi-instance pool across loopback, LAN, and Tailscale (environment variable):**

```sh
export WEBTILE_SEARCH_SEARXNG_URLS="http://127.0.0.1:8888,http://192.168.1.20:8888,http://100.64.0.9:8888"
```

**Persistent configuration (`config.toml` or `0600` `credentials.toml`):**

```toml
# ~/.config/webtile/search/config.toml
searxng_urls = [
  "http://127.0.0.1:8888",
  "http://100.64.0.9:8888",
]
```

How the multi-instance pool works:

- **Per-host startup IP pinning:** Every configured SearXNG hostname is resolved once at startup and pinned via an independent `HostPinnedDialer`. Loopback, RFC 1918 LAN, and Tailscale (`100.64.0.0/10`) SearXNG endpoints work even while `allow_private` remains `false` for all other engines. Redirects from SearXNG are always refused (`NoRedirects`).
- **Automatic failover and cooldown:** Requests rotate across healthy instances. If an instance errors, times out, returns HTTP 429/403, or responds empty with unresponsive upstreams, Webtile Search places that instance in exponential per-instance cooldown (`15s -> 30s -> 60s`) and immediately fails over to the next healthy instance in the pool.
- **Full vertical coverage:** SearXNG participates in `web`, `auto`, `news` (`categories=news`), and `docs` (`categories=general,it`) queries, forwarding `time_range`, `safesearch`, `language`, and `site:` domain scopes.

### 4. Optional WireGuard Egress

Webtile Search and SearXNG each support independent WireGuard egress:

- **Webtile Search outbound tunnel:** Initialize a dedicated per-product WireGuard config (`webtile-search egress init`, mode `0600`) and switch egress with `webtile-search egress wireguard` (or `WEBTILE_SEARCH_EGRESS=wireguard`). Traffic dials fail-closed through userspace `wireguard-go` netstack. Never share a WireGuard private key across sibling Webtile tools (`webtile-search doctor` warns if a duplicate key is detected).
- **SearXNG upstream VPN egress:** To send SearXNG's own upstream queries through a VPN container (such as a WireGuard/Gluetun sidecar), publish `127.0.0.1:8888:8080` on the VPN service and set `network_mode: "service:wireguard"` on the `searxng` service in `compose.yml`.

---

## Local RSS and Atom Feeds (`feeds.toml`)

Local RSS 2.0 and Atom 1.0 feeds provide a fast, zero-key, unblockable news and changelog supply that pairs with both Profile 1 and Profile 2.

- **Configuration path:** `<configDir>/webtile/search/feeds.toml` (override with `WEBTILE_SEARCH_FEEDS_PATH`).
- **Curated open packs:** Enable a built-in pack in `config.toml` (for example `feeds_pack = "tech"`) or define custom release blogs, engineering feeds, and internal status feeds directly in `feeds.toml`.
- **Lazy refresh and conditional caching:** Feeds are fetched lazily only when a query actually invokes the `feeds` engine—never during MCP `initialize`, `webtile-search doctor`, or `setup`. Conditional `ETag` (`If-None-Match`) and `If-Modified-Since` headers avoid redundant downloads, cached entries are stored under `<cacheDir>/webtile/search/feeds-cache.json` (`0600`), and matching runs locally in under a millisecond with deterministic BM25 and recency scoring.
- **SSRF and privacy guarantees:** Every feed fetch routes through the SSRF-pinned dialer with strict response body caps and host redirect checks. Private, loopback, link-local, CGNAT, and cloud metadata addresses are refused unless you explicitly opt in with `--allow-private` / `WEBTILE_SEARCH_ALLOW_PRIVATE=true` (for example, to index an intranet feed).

---

## Brave Search API Feature Parity

Webtile Search reproduces the agent-facing capabilities of commercial search APIs using pure deterministic Go—no hosted keys and no external model weights required:

| Capability | Commercial API Equivalent | Self-Hosted Webtile Search Implementation |
| --- | --- | --- |
| Freshness and age filtering | `freshness` (`pd`, `pw`, `pm`, `py`) + `page_age` | `timeRange` (`day`, `week`, `month`, `year`) forwarded to SearXNG, HN, Wikinews, and local feeds; timestamps normalized to RFC 3339 UTC (`publishedAt`) with bounded freshness scoring |
| News vertical | Dedicated news endpoint | `vertical: "news"` fuses SearXNG `news` (`brave.news`, `bing news`, `qwant news`, `wikinews`), HN stories, Wikinews MediaWiki API, and local RSS/Atom feeds |
| Discussions and community | Discussions / forum snippets | Tier-A Hacker News Algolia API + Stack Exchange API fused alongside web hits |
| Multi-engine consensus | Independent web index authority | Cross-engine RRF (`k=60`) plus bounded upstream consensus scoring from SearXNG's `results[].engines` (`upstreamEngines`, `upstreamCount`) without double-counting direct engines |
| Official docs authority | Domain boosting / Goggles | Deterministic host/brand/docs-subdomain authority (`docs.*`, `developers.*`, `pkg.go.dev`, `docs.rs`, `*.readthedocs.io`) and boilerplate/tutorial noise suppression |
| Domain scoping | `site:` / domain filters | Subdomain-aware `includeDomains` and `excludeDomains` (up to 20 each), forwarded as scoped web queries and enforced post-normalization |
| Entity infoboxes and telemetry | Infobox / rich metadata | SearXNG `infoboxes` attached under `structured.infobox` (or emitted as clean hits), plus `unresponsive_engines` surfaced in per-engine `engines[].reason` and honest 3-state verdicts (`ok`, `partial`, `unavailable`) |
| Token budgets and batch spill | Compact snippet / batch limits | Per-query `maxSnippetChars` / `maxResponseChars` caps plus concurrent `search_batch` (up to 10 queries) that spills oversized payloads (`> 80,000` chars) to `fullOutputPath` |
