# Webtile Search (`webtile-search`) — Product & Architecture Specification (v0.2)

> **Status:** v0.2 architecture and protocol specification for `webtile-search`.
> **Repository / Module:** `webtile-oss/search` (`github.com/webtile-oss/search`) · **Binary & MCP Server:** `webtile-search` · **License:** MIT
> **Product URL:** `https://webtile.sh/search/` · **Default Daemon Bind:** Unix socket `$XDG_RUNTIME_DIR/webtile/search/daemon.sock` (`0600`, `--listen off` on auto-start) or explicit `serve` on `127.0.0.1:4244` (loopback TCP on Windows).

---

## 1. Purpose, Product Promise, and Suite Boundaries

### 1.1 Product Promise
Webtile Search is a self-hosted, single-binary Go search engine and native MCP server built for AI coding and research agents:
- **Reliable zero-key vertical search** out of the box across official, documented public JSON/Atom primary-source APIs (GitHub repositories & issues, npm, PyPI exact lookups, crates.io + sparse index, pkg.go.dev `/v1beta`, OpenAlex, arXiv, Crossref, Hacker News Algolia, Wikipedia/Wikimedia, Stack Exchange, optional GDELT, and `/llms.txt` outlines).
- **Best-effort zero-key general web search** via DuckDuckGo HTML (`--tls-profile chrome` default), optional key-gated/opt-in Marginalia (`api2.marginalia-search.com`), and optional anonymous Mwmbl—honestly reporting degraded/blocked status rather than faking empty results.
- **Seamless self-hosted & BYOK expansion (Tier C):** Optional local/LAN/Tailscale SearXNG bridge and optional BYOK adapters (Kagi, Exa, Tavily, Brave API, Serper, Parallel, Mojeek API) fused through the same RRF ranker, cache, and MCP contract. When the zero-key web lane is unhealthy, `doctor` and `setup` may hint **free paths only** (local SearXNG URL, free Marginalia key), never paid APIs.

### 1.2 Complementary 4-Tile Webtile Suite (Zero Hard Coupling)

| Product | Binary / MCP Key | Default HTTP Port | Core Job | Explicit Non-Overlap |
| --- | --- | :---: | --- | --- |
| **Webtile Scrape** | `webtile-scrape` | `127.0.0.1:4242` | Fetch known URLs (1–100 at once) to clean Markdown/links/screenshots; HTTP/2 first, lazy Chromium CDP fallback; `map` via sitemaps/robots/links. | No web search discovery; no persistent disk cache; no local LSP. |
| **Webtile Focus** | `webtile-focus` | `127.0.0.1:4243` | Local workspace LSP intelligence (`definition`, `references`, `hover`, `symbols`) and honest 3-state edit-introduced compiler `diagnostics`. | No web search; no URL fetching; no bundled style linters. |
| **Webtile Search** | `webtile-search` | `127.0.0.1:4244` | External discovery & structured primary-source lookup: zero-key vertical APIs + best-effort web metasearch + optional SearXNG/BYOK, ranked with RRF in token-lean JSON/Markdown. | No Chromium / full-page scraping (delegated to `webtile-scrape`); no `sitemap.xml` mapping (`webtile-scrape map`); no local workspace LSP (`webtile-focus`); no local bug-pattern store (`webtile-track`); no built-in LLM synthesis. |
| **Webtile Track** | `webtile-track` | `127.0.0.1:4245` | Local codebase bug-pattern memory (`lookup`, `record`, `feedback`, `inspect`, `precheck`) backed by pure-Go SQLite FTS5 and optional silent agent hooks. | No web search; no URL fetching; no workspace LSP. |

**Zero-dependency standalone guarantee:** Installing `webtile-search` alone requires none of `webtile-scrape`, `webtile-focus`, or `webtile-track`. `webtile-search` never bundles Chromium, never silently invokes sibling binaries, and only performs a read-only `exec.LookPath` check in `doctor` and `engines` (`scrapeDetected`, `focusDetected`, `trackDetected`) so agents know when sibling Webtile tools are available to hand off URLs, local code lookups, or bug-pattern memory.

---

## 2. Design Goals and Explicit Non-Goals (v0.1)

### 2.1 Design Goals
1. **Single static Go binary (`CGO_ENABLED=0`, Go 1.27+):** Linux, macOS, and Windows with no Docker, Redis, Python, Node.js, or Chromium required. *(Binary size, startup latency, and cold/warm RSS are reported only after in-house measurement with workload and method—never promised as unmeasured targets.)*
2. **Shared per-user local daemon:** Multiple agent sessions and subagents share one warm connection pool, per-engine rate limiter, circuit breaker, in-flight coalescer, and bounded ephemeral RAM TTL cache; daemon auto-exits after `30m` idle.
3. **Honest 3-state verdicts (`ok` | `partial` | `unavailable`):** Rate limits, CAPTCHAs, parse drift, and timeouts are surfaced explicitly in `engines[]` with a closed status enum—never disguised as "0 results found."
4. **URL de-cloaking, canonicalization, source & license attribution:** Unwraps known redirect/cloaking wrappers (DDG, Bing, Google, Yahoo, Brave `/go/v1/`), strips tracking params, deduplicates across engines, enforces `includeDomains`/`excludeDomains`, and attaches `sources[]` and per-result `license`/`attribution` metadata.
5. **Token-lean bounded output with Scrape-aligned batch spill:** Hard response caps (`24,000` chars single search; `80,000` chars `search_batch` spill matching `webtile-scrape`'s `scrape_batch` contract).
6. **Strict security, privacy, and etiquette defaults:** Zero PII in headers, opt-in `contactEmail` (empty by default, never read from git/OS), zero raw queries in default logs (omitted or per-process random-key HMAC-SHA256), Scrape-parity atomic SSRF `PinnedDialer` with RFC 8305 Happy Eyeballs 250 ms staggered dual-stack racing, per-engine fixed host allowlists refusing off-host redirects, `0600` credentials file, `WEBTILE_*` env scrubbing, and optional fail-closed rootless WireGuard egress.
7. **Permissive open-source stack:** Written from scratch in Go (MIT), depending exclusively on MIT, BSD-2/3, ISC, Apache-2.0, and Unlicense modules (verified via `make check-licenses`).

### 2.2 Explicit Non-Goals (v0.1)
- No Chromium browser rendering, full-page HTML-to-Markdown scraping, or `/llms-full.txt` / `sitemap.xml` crawling (`webtile-scrape` owns those).
- No built-in LLM synthesis or bundled neural reranker weights (pluggable `fusion.Reranker` seam only).
- No automated CAPTCHA / proof-of-work solving (PoW-walled or ToS-hostile web scrapers are excluded).
- No persistent search history database on disk (only bounded ephemeral RAM cache plus Scrape-aligned temporary `search_batch` spill files under `<userCacheDir>/webtile/search/spill/` when `spillToFiles` is enabled).
- No local workspace LSP or codebase indexing (`webtile-focus` owns that).

---

## 3. System Architecture, Daemon Model, and Package Layout

### 3.1 Package Layout
Follows Webtile's `cmd/` + `internal/` explicit-DI layout (zero global mutable state):

```text
cmd/webtile-search/      # Thin entrypoint & CLI command registry (`cmd/webtile-search/cli`)
internal/
  brand/                 # Brand metadata, ProductSearch, Catalog() synced with catalog.json, WEBTILE_SEARCH_* helpers
  config/                # Layered config (CLI flags > WEBTILE_SEARCH_* > config.toml > defaults), 0600 credentials loader, security fingerprint
  serr/                  # Typed wire error codes & Scrape-aligned HTTP status mapping
  version/               # Build version, commit, date
  engine/                # Core interfaces (Engine, LookupEngine, Reranker, Service) and wire structs
  netutil/               # Scrape-parity SSRF PinnedDialer, RFC 8305 250ms Happy Eyeballs, per-engine host-locked transport, pinned SearXNG transport
  egress/                # Direct dialer + optional fail-closed rootless wireguard-go netstack + cross-product wg.conf duplicate-key detector
  httpclient/            # Tier A honest-UA stdlib HTTP/2 client + Tier B utls/fhttp client (default --tls-profile chrome), body/encoding caps
  urlnorm/               # Redirect/cloaking unwrapper, tracking-param stripper, canonicalizer + fuzz tests
  cache/                 # Bounded ephemeral in-memory LRU TTL cache (16 MiB default, ok 5m/15m, partial <=60s, never unavailable)
  scheduler/             # Split Tier A/B FIFO semaphores, per-engine token bucket + Retry-After, circuit breaker, cancel-safe singleflight
  metrics/               # Lock-free atomic telemetry counters
  engines/
    vertical/            # Tier A: github, npm, pypi, crates, gopkg, openalex, arxiv, crossref, hn, wikipedia, wikinews, stackexchange, gdelt, feeds, llms_txt
    web/                 # Tier B: ddg (default), marginalia (opt-in/key-gated), mwmbl (best-effort)
    byok/                # Tier C: searxng, kagi, exa, tavily, brave_api, serper, parallel, mojeek_api (all strictly opt-in)
  feeds/                 # Zero-dependency stdlib RSS 2.0 / Atom 1.0 parser, feeds.toml loader, curated packs, lazy conditional cache, local BM25 ranker
  searxnginit/           # Hardened loopback-only compose.yml + 0600 settings.yml generator for `webtile-search searxng init`
  router/                # Rule-based zero-LLM router (auto/verticals, docs -> package registry -> domain resolution)
  fusion/                # Domain filter, canonical dedup, weighted RRF (k=60) + lexical tie-break, pluggable Reranker seam
  pipeline/              # Single search, batch search (Scrape-aligned 80k spill), entity lookup, 3-state verdict aggregation
  daemon/                # Shared local daemon: Unix 0600 socket (--listen off on auto-start), Windows loopback TCP, mismatch guard, 30m idle exit
  httpapi/               # REST API (/v1/*, /health/*, /metrics, /mcp), Host guard (FORBIDDEN_HOST 403), Bearer auth, BODY_TOO_LARGE 413
  mcpserver/             # Native MCP server ("webtile-search", stdio + Streamable HTTP, 4 strict closed-schema tools)
  service/               # Local Service implementation + spill manager
  client/                # Daemon IPC client (Unix socket or loopback TCP)
  app/                   # Dependency injection container wiring all subsystems
  setup/                 # Harness MCP + SKILL.md registration (Claude, Codex, Grok Build (formerly Cursor) via grok/cursor, Pi, opencode), update-check setting (`--update-check=on|off`; on by default, never asked)
  agentskill/            # Embedded webtile-search/SKILL.md with managed marker
  update/                # Atomic checksum-verified GitHub Releases self-updater
  updatecheck/           # Daily release check (on by default, notify only) + https://webtile.sh/products.json one-time sibling announcement
catalog.json             # Canonical multi-product catalog (scrape, focus, search, track) verified by unit test
```

### 3.2 Shared Daemon Security & Attachment Model
- **Socket path limit:** A Unix socket path may be at most 107 bytes on Linux and 103 bytes on macOS and the BSDs. When `XDG_RUNTIME_DIR` is set, the default socket is `$XDG_RUNTIME_DIR/webtile/search/daemon.sock`, or, when that path is too long, a short `<temp dir>/wts-<hash>/daemon.sock` whose hash names the user and the `XDG_RUNTIME_DIR` value, so each runtime directory keeps its own daemon. `/run/user/<uid>` is never used in that case. When `XDG_RUNTIME_DIR` is unset, the default is the first of these that fits: on Linux, a private (`0700`, owned by the user) `/run/user/<uid>/webtile/search/daemon.sock`, so a process that lost `XDG_RUNTIME_DIR` (a harness that scrubs an MCP server's environment) still reaches the same daemon; `<user cache>/webtile/search/run/daemon.sock`; and a short `<temp dir>/wts-<hash>/daemon.sock`, where the hash names the user and the cache folder. The daemon creates the `wts-<hash>` directory with mode `0700`. With no path that fits, the daemon is reached over loopback TCP. An explicit `--socket` or `WEBTILE_SEARCH_SOCKET` over the limit is a usage error (exit `2`) that names the limit, and no command starts a daemon for it.
- **Socket-only auto-start on Unix:** When `webtile-search mcp` or CLI auto-starts a local daemon on Linux/macOS, it starts with `--listen off` (serving the default socket at mode `0600` in a `0700` dir—identical to `webtile-scrape`). Explicit `webtile-search serve` binds `127.0.0.1:4244` + Unix socket; Windows uses loopback TCP `127.0.0.1:4244` (matching `webtile-scrape`).
- **BYOK TCP authentication rule:** If any Tier C paid BYOK key is configured and TCP listening is enabled (even on loopback), `--auth-token` / `WEBTILE_SEARCH_AUTH_TOKEN` is **mandatory** (exit `2` if missing) so other local users on a multi-user host cannot spend paid API credits.
- **Credentials file (`0600`):** Daemon BYOK keys and tokens should live in `<userConfigDir>/webtile/search/credentials.toml` (regular file, `0600` on Unix, owner-only) rather than relying on whichever MCP client happened to start the daemon. On Windows the file is refused when its access list lets `Everyone`, `BUILTIN\Users` or `Authenticated Users` read it; `icacls <file> /inheritance:r /grant:r "%USERNAME%:F"` makes it private. A default config or credentials path whose parent is not a directory (for example an `XDG_CONFIG_HOME` below a regular file in a sandbox) counts as no file; an explicit `WEBTILE_SEARCH_CONFIG_FILE` or `WEBTILE_SEARCH_CREDENTIALS_FILE` still reports the error.
- **Unusable daemon directory:** When the daemon's runtime directory, lock or socket cannot be set up (a read-only home, uid `nobody`, a sandbox), `webtile-search mcp` and `webtile-search engines` answer in their own process and print one notice on stderr that names `XDG_RUNTIME_DIR` and `XDG_CACHE_HOME` as the fix. `doctor` still reports the daemon problem.
- **Foreign `Origin`:** The TCP listener answers a request whose `Origin` header is not a loopback origin of the listener with `403 FORBIDDEN_HOST`. Requests without `Origin` (CLI clients, agents) are unaffected.
- **Refused requests are answered:** When a request is refused before its body is read (wrong `Content-Type`, foreign `Host` or `Origin`), the daemon reads and discards up to 1 MiB of the unread body for at most 250 ms before it closes the connection, so the client receives the error instead of a connection reset (which Windows clients saw before). A larger body, or one still arriving after 250 ms, can still end in a reset. Requests with `Expect: 100-continue` are answered at once.
- **Attachment security mismatch guard:** On attach, the client probes `GET /health/readiness` and refuses to attach if the running daemon's `egressMode`, `allowPrivate`, or `credentialsFingerprint` (HMAC of configured key names/sources, never secret values) differs from what the caller requested: CLI commands exit `1`, and `webtile-search mcp` sends nothing to that daemon and returns the refusal from every tool call.
- **Version replacement on attach:** A release binary that finds an auto-started daemon running an older release or an unreleased build (for example one left running by an update) stops it and starts its own under the start lock. A daemon counts as auto-started when its readiness reports `autoStarted` (clients spawn `serve --auto-started`), or, for earlier builds that do not report it, when its command line read through the Unix socket peer credentials is the `serve --listen off --socket` line those clients spawned. Stopping first sends `POST /v1/daemon/shutdown` (JSON body required, same Host allowlist and Bearer check as every route); daemons without that route receive `SIGTERM` (same user only), then `SIGKILL` if they do not exit in 15 seconds. The new daemon starts only after the old process released its socket lock. An explicitly started daemon (`serve` by hand) that is older, or any daemon that is newer, is used as it is and a warning is logged; `doctor` shows it as `WARN`. Development builds attach to any version. `webtile-search daemon status` shows the running daemon and `webtile-search daemon stop` stops it. The installers stop auto-started daemons of the binary they replace and leave an explicitly started `serve` running with a note (the Windows installer stops every `serve` of the binary before it replaces the in-use exe).
- **Lazy start and errors reach the harness:** `webtile-search mcp` attaches to the daemon (and starts one when none runs) on the first `tools/call`; `initialize` and `tools/list` start nothing, so a harness that only lists the tools leaves no daemon behind. When it cannot attach, it keeps serving; each tool call retries and, on failure, returns `DAEMON_UNAVAILABLE` with the cause, so the harness shows it instead of only "MCP connection closed". `webtile-search doctor` reports the running daemon's version and whether this binary accepts it, then starts `webtile-search mcp` as a harness does and calls the `engines` tool (`--skip-mcp` skips that step, which can start or replace the daemon; with `--skip-mcp`, `doctor` starts no program at all). Over stdio, a client that writes its requests and closes stdin at once still receives every response: the server waits up to 30 seconds for the requests it has read to be answered before it exits. The stdio server reads one JSON-RPC message per line and keeps the session open on bad input: a line that is not JSON gets `-32700 Parse error`, a line that would end the session (for example `{}` or a non-`2.0` version) gets `-32600 Invalid Request`, and a JSON-RPC batch array gets `-32600` (`batch requests are not supported`) unless the session negotiated protocol `2024-11-05` or `2025-03-26` and the `initialize` result has been sent. A batch that repeats a request id also gets `-32600`.

---

## 4. Engine Taxonomy, Rule-Based Routing, and Upstream Resilience

### 4.1 Tier A — Zero-Key Official Primary-Source Engines
All Tier A engines use **stdlib HTTP/2** (`std` TLS) with honest contact UA `webtile-search/<version> (+mailto:hello@webtile.sh; https://webtile.sh/search/)` (plus optional user `WEBTILE_SEARCH_CONTACT_EMAIL` for polite pools—empty by default, never read from git/OS), fixed per-engine host allowlists, and redirect refusal on authenticated clients.

| Engine ID | Vertical | Default | Endpoint & Verified Keyless Limits | License / Attribution |
| --- | --- | :---: | --- | --- |
| `github` | `code` | On | `api.github.com/search/{repositories,issues}` (repos & issues only; code search requires auth). Unauth: 10 req/min (1 req/6s bucket); auth: 30 req/min via explicit `WEBTILE_SEARCH_GITHUB_TOKEN` (never reads ambient `GITHUB_TOKEN` unless `--github-token-source=env` is opted in). | Per-repo SPDX |
| `npm` | `packages` | On | `registry.npmjs.org/-/v1/search` & `/<pkg>`; lazy weekly download stats via `api.npmjs.org` on `lookup` only. | Per-package SPDX |
| `pypi` | `packages` | On (`lookup`) | `pypi.org/pypi/<pkg>/json` — **exact-name `lookup` only** (PyPI disabled XML-RPC/`pip search`). Keyword Python package discovery uses web lane `site:pypi.org`. | Per-package metadata |
| `crates` | `packages` | On | `crates.io/api/v1/crates` (`1 req/s`, identifying UA per RFC 3463) for keyword search; `index.crates.io` sparse index (no rate limit) for exact `lookup`. | Per-crate SPDX |
| `gopkg` | `packages` | On | `pkg.go.dev/v1beta/search`, `/v1beta/package/{path}` (beta API launched 2026-05-21, fixture-tested) + `proxy.golang.org` version fallback. | Per-module license |
| `openalex` | `papers` | On | `api.openalex.org/works` (metered since Feb 2026: ~\$0.10/day keyless ≈ 100 searches/day/IP, 10 req/s; singleton DOI/ID lookups are free). Optional user `WEBTILE_SEARCH_OPENALEX_API_KEY` (never a shared Webtile key). | `CC0-1.0` |
| `arxiv` | `papers` | On | `export.arxiv.org/api/query` (Atom XML); strict `1 req/3s` limiter. | arXiv / per-paper |
| `crossref` | `papers` | On | `api.crossref.org/works` (public pool: concurrency `1`, lists `1 req/s`, singletons `5 req/s`; polite pool via opt-in `contactEmail`: lists `3 req/s`, concurrency `3`). Exact DOI queries hit `/works/<doi>` directly. | `CC0-1.0` metadata |
| `hn` | `discussions`, `news` | On | `hn.algolia.com/api/v1/search` and `/api/v1/search_by_date` (`tags=story`, `numericFilters=created_at_i>...` for `news`/time ranges; `10,000 req/hr/IP`). | Link attribution |
| `stackexchange` | `discussions` | On | `api.stackexchange.com/2.3/search/advanced` with a public filter that returns question and answer bodies in the same request: the snippet starts with the question text and `structured` carries `questionText` and `topAnswerText` (accepted answer, else highest score; 2,000 characters each), because Stack Overflow pages usually answer scrapers with a Cloudflare challenge (`300 req/day/IP` keyless; non-secret Stack Apps key raises to `10,000/day/IP`; honors API `backoff` field). | `CC-BY-SA-4.0` |
| `wikipedia` | `reference` | On | `en.wikipedia.org/w/api.php` & `/api/rest_v1/page/summary/` (concurrency `<= 3`, `200 req/min` with contact UA). | `CC-BY-SA-4.0` |
| `wikinews` | `news` | On | `en.wikinews.org/w/api.php` (MediaWiki search API, `formatversion=2`, recency sort on time range, concurrency `2`, `2 req/s` with contact UA). | `CC-BY-SA-4.0` |
| `gdelt` | `news` | Opt-in (`off` default) | `api.gdeltproject.org/api/v2/doc/doc` (single-flight `1 req/5s`, `3s` hard per-request cap, fast 2-timeout `5m` circuit breaker; off by default unless `vertical: "news"` or explicitly enabled). | Source link attribution |
| `feeds` | `news`, `web` | Opt-in (`off` until configured) | Local RSS 2.0 / Atom 1.0 aggregator (`feeds.toml` or curated `feeds_pack`; lazy conditional `ETag`/`If-Modified-Since` refresh, `15m` TTL cache, SSRF-pinned dialer, local BM25 + recency ranker). Zero network I/O when unconfigured. | Source link attribution |
| `llms_txt` | `docs` / `lookup` | On | Direct `https://<domain>/llms.txt` ONLY (never `/llms-full.txt`, never `sitemap.xml`). Checks `robots.txt`, `2 MiB` body cap, public-only `PinnedDialer`. Returns `not_found` with hint to run `webtile-scrape map <domain>` when absent. | Site-defined |

### 4.2 Tier B — Best-Effort Zero-Key Web Metasearch
- **Excluded engines:** `stract` (archived/dead), `mojeek` HTML (ToS ban + ALTCHA PoW), `startpage` (ToS ban + Anubis PoW), and `brave_html`/`bing_html`/`yahoo_html` (excluded from v0.1; users wanting those point Tier C `searxng` at their own SearXNG instance).
- **Shipped Tier B adapters:**
  - `ddg` *(default enabled)*: DuckDuckGo HTML (`html.duckduckgo.com/html/`), uses `--tls-profile chrome` default (`utls/fhttp`; standard Go TLS available via `--tls-profile std`). On macOS, with the default Chrome profile, requests to this host use the Firefox TLS profile (a configured `firefox` or `std` profile is used as configured), because DuckDuckGo's HTML endpoint has answered the Chrome profile with its anomaly page on macOS. Tier B requests carry a user agent (and, for Chrome, a `Sec-Ch-Ua-Platform` hint) that names the running operating system: Linux, macOS or Windows. Unwraps `/l/?uddg=`, detects HTTP 202 anomaly/CAPTCHA challenges and DOM drift honestly (`blocked` / `parse_drift`), storm-safe per-engine pacing (`concurrency 1`, `0.5 req/s`, burst `1`), and immediate progressive `blocked` cooldown (`3m -> 30m -> 2h -> 6h`, reset on `ok` or `empty`) so concurrent bursts hit a blocked endpoint at most once. Blocked levels and cooldown deadlines persist in `<user cache dir>/webtile/search/engine-blocks.json`, so new MCP sessions, CLI runs and daemon restarts keep honoring a block instead of starting again at `3m`; the file is best effort and a corrupt or unreadable file is ignored.
  - `marginalia` *(on by default with the shared public key since 2026-12-19; previously opt-in under D3)*: Uses current `api2.marginalia-search.com` (`API-Key` header): a user-supplied `WEBTILE_SEARCH_MARGINALIA_API_KEY`, else the shared `public` key. `WEBTILE_SEARCH_MARGINALIA_PUBLIC=0` (or `marginalia_public = false`) turns the shared key off. Every result carries `license: "CC-BY-NC-SA-4.0"` (non-commercial).
  - `mwmbl` *(best-effort secondary, enabled when reachable)*: Anonymous open index API (`api.mwmbl.org` / `developer.mwmbl.org`), strict per-engine host allowlist + conservative rate limit + circuit breaker.
- **Quorum rule:** Dispatches all enabled, non-cooldown Tier B engines (minimum `1` healthy engine). Every adapter enforces a **fixed host allowlist** refusing any off-host redirect (preventing future domain-takeover query leaks like Stract's).
- **TLS profile rationale (`--tls-profile chrome` default):** DuckDuckGo HTML frequently issues HTTP 202 anomaly blocks against Go stdlib TLS fingerprints (`ddgs#498`, `4get#100`, `opencode#63181`). Using `utls/fhttp` (`chrome` profile, identical to `webtile-scrape`) preserves reliability on residential IPs without solving CAPTCHAs or violating `html.duckduckgo.com/robots.txt` (`Allow: /`). Tier A official APIs never use browser TLS impersonation.

### 4.3 Tier C — Optional Self-Hosted & BYOK Adapters (Strictly Opt-In)
- `searxng` (`WEBTILE_SEARCH_SEARXNG_URL`, `WEBTILE_SEARCH_SEARXNG_URLS`, or `searxng_urls` in config/credentials): Dedicated no-redirect per-host IP-pinned client pool supporting loopback, LAN (`192.168.0.0/16`), and Tailscale (`100.64.0.0/10`) without weakening general SSRF protection for any other engine, with automatic failover across healthy instances, `web`/`news`/`docs` vertical coverage, full upstream `engines[]` consensus + `publishedDate` + `infoboxes` extraction, and one-command `webtile-search searxng init` bootstrap. Reported explicitly in `webtile-search doctor` (see `docs/SELF_HOSTING.md`).
- Paid BYOK adapters (`kagi`, `exa`, `tavily`, `brave_api`, `serper`, `parallel`, `mojeek_api`): Disabled unless configured in `credentials.toml` (`0600`) or `WEBTILE_SEARCH_<ID>_API_KEY`. Prefer header auth (`Authorization` / `X-API-Key` / `X-Subscription-Token`) and refuse redirects on every BYOK client.

### 4.4 Rule-Based Zero-LLM Router (`internal/router`)
Verticals: `auto`, `web`, `code`, `packages`, `papers`, `discussions`, `reference`, `docs`, `news`.
1. **Exact identifier short-circuits (`vertical: "auto"`):**
   - DOI (`10.\d{4,9}/...`) or `arXiv:\d{4}\.\d{4,5}` → `papers` (`crossref`, `openalex`, `arxiv`); falls back to `web` only if empty/failed.
   - Ecosystem prefix (`npm:`, `pypi:`, `cargo:`, `go:`) → matching `packages` engine; falls back to `web` if empty/failed.
2. **General `vertical: "auto"` (always includes web lane):**
   - Always runs all healthy enabled Tier B web engines (plus enabled Tier C engines) alongside bounded vertical enrichment (at most 1–2 relevant Tier A engines capped in RRF slots so verticals never crowd out web results).
   - If Tier A vertical engines answer while the Tier B web lane fails, verdict is `"partial"`, never `"unavailable"`.
   - **Core-keyword retry:** `github`, `stackexchange`, `hn` and `mwmbl` match only results that contain every query term, so long natural-language queries come back `empty`. When one of them returns `empty` for a query longer than three words, `Pipeline` retries it once, inside the same engine slot and after waiting for one rate-limit token, with the first three content words (function words and generic request words such as "how", "best", "example" or "using" are dropped). Queries with quotes, `field:` operators, `-` exclusions or `AND`/`OR`/`NOT` are never reduced. The engine's `reason` says `retried with core keywords "..."` (or `also empty with core keywords "..."`), and a failing retry status (for example `rate_limited`) is reported instead of `empty` so circuits see real upstream state.
   - **Long questions (7+ words):** conjunctive engines and `wikipedia` receive the first three content words directly (reason `core keywords "..."`); `wikipedia` hits whose title shares no content word with the question are dropped (counted in the reason).
   - **Recency intent:** auto queries containing "latest", "recent", "recently", "this week", "this month", "today", "yesterday", "outage(s)", "just released", "newly released" or "announced" keep every web engine and add up to two dated news engines (`hn` by date, `wikinews`), and fusion ranks dated results with the news freshness curve. `gdelt` stays opt-in: on 2026-12-19 it answered HTTP 429 after about 12 s and then timed out.
   - **Dates from URLs:** hits without `publishedAt` get one from a date in the URL path (`/2024/06/17/`, `/2024/06/`, `2024-06-17-slug`; years 1995 to next year, never in the future), with `structured.dateSource: "url"`.
   - **Degraded-web Tier A rescue:** When `auto`/`web` (without explicit `includeEngines`) sees a degraded Tier B engine and returns fewer than 3 fused results (or fewer than 5 total candidates), `Pipeline` triggers a bounded `1.5s` Tier A rescue pass (`hn`, `wikipedia`, plus `github` for code/dev/tool queries, respecting `excludeEngines` and cooldowns), records rescue engines transparently in `routing` and `engines[]`, and preserves honest `partial` verdicts.
   - **Soft tail cutoff:** Once at least one dispatched engine returns usable hits, remaining slow best-effort stragglers (`TierB` and `gdelt`) are capped to a bounded grace window (`max(2.5s - elapsed, 1.5s)`, bounded by `timeoutMs`) so fast answers return promptly without waiting on a hanging tail; soft-tail cancellations do not unfairly penalize healthy Tier B circuit breakers.
3. **`vertical: "docs"` resolution:**
   - Extracts candidate package/library token from query → queries package registry metadata (`npm` `homepage`, `pypi` `project_urls.Documentation`, `crates` `documentation`, `gopkg` URL) to discover authoritative doc domain(s) → runs domain-scoped web search (`includeDomains`) + checks `llms_txt` on the primary domain if available, plus `github` README/repo metadata.

---

## 5. URL De-Cloaking, Fusion, Reranking, and Scrape-Aligned Batch Spill

### 5.1 URL De-Cloaker & Canonicalizer (`internal/urlnorm`)
- Unwraps DuckDuckGo `/l/?uddg=`, Bing `/ck/a?...&u=a1...`, Google `/url?q=`, Yahoo `/RU=.../RK=...`, and detects Brave `/go/v1/` cloaked links (marking `cloaked: true` and downranking rather than emitting silently — keeps de-cloaking active for SearXNG results too!).
- Strips tracking params (`utm_*`, `fbclid`, `gclid`, `mc_cid`, `mc_eid`, `ref_src`, `si`, `spm`) while preserving meaningful query keys.
- Lowercases scheme/host, strips default ports, rejects non-`http(s)` and credential-bearing URLs (`user:pass@host`). Covered by Go fuzz targets (`go test -fuzz`).

### 5.2 Deterministic Fusion & Pluggable Reranker (`internal/fusion`)
1. Applies `includeDomains` / `excludeDomains` before scoring and top-N slicing.
2. Merges duplicate canonical URLs across engines into one item, preserving all `sources[]` (`{engine, tier, rank}`) and preferring richer Tier A descriptions.
3. **Defined Score Formula (Pure Go, Zero Neural Weights):**
   $$\text{score}(d) = \sum_{e \in \text{sources}(d)} \frac{w_e}{60 + \text{rank}_e(d)} + 0.04 \cdot \text{fieldedOverlap}(q, d) + \text{authority}(q, d) + \text{surfaceAdj}(q, d)$$
   where `w_e` defaults to `1.0` (`1.15` for Tier A vertical matches when a vertical was explicitly requested), `fieldedOverlap` scores normalized query tokens (with light singular/plural matching and bounded `[1, 2]` rarity weighting on pools of 4+ candidates) across domain, title, URL path, and non-boilerplate snippet fields, `authority` boosts official product documentation hosts/paths whose domain matches query brand terms, `surfaceAdj` gently downranks third-party tutorials, stale dated changelogs, and code-host tracker/login-wall chrome unless the query asks for them, bounded SearXNG multi-engine upstream consensus and `PublishedAt` freshness bonuses reward multi-engine agreement and recent coverage without overriding official brand documentation, and tie-breaks favor multi-engine consensus count then canonical URL order.
4. **Pluggable `Reranker` seam** (`Rerank(ctx, query, candidates) ([]float64, error)`) matches `webtile-focus`'s `symsearch.Scorer`; defaults to `nil` in v0.1.

### 5.3 Token-Lean Budgets & Scrape-Aligned Batch Spill
- **Single search:** `maxResults` default `10` (`1..50`), `maxSnippetChars` default `320` (`80..2000`), hard response cap `maxResponseChars` default `24000` (`2000..100000`).
- **Batch search (`search_batch`):** Up to `10` query objects (`queries` is an array of objects only—no string/object union).
- **Spill-to-files parity with `webtile-scrape`:**
  - `spillToFiles` bool parameter: MCP default `true`, REST default `false`.
  - Threshold: **`80,000` characters** total serialized output.
  - Directory: `<userCacheDir>/webtile/search/spill/batch-<UTC>-<random>/NNN-<slug>.json` (`0600` in `0700` dir; refuses symlinked spill root).
  - Response field: `fullOutputPath` plus compact top-3 result excerpts per query.
  - Retention & cap: reaped at daemon start and hourly for files older than **24 hours**, with a **256 MiB** total spill-dir cap (CLI `--standalone` prints the spill path and leaves reaping to the next run or manual removal).

---

## 6. 3-State Honesty & Scrape-Aligned Error Contract (`internal/serr`)

### 6.1 Closed `engines[].status` Enum
`ok` | `empty` | `blocked` | `rate_limited` | `parse_drift` | `timeout` | `cooldown_skipped` | `error` | `disabled`.

### 6.2 3-State Result Verdict (`status`)
- **`ok`:** Selected active engines met quorum cleanly (cooldown-skipped engines replaced by healthy substitutes do NOT downgrade `ok` to `partial`). When only a single Tier B engine answered with zero results, `singleEngineEmpty: true` is surfaced alongside `status: "ok"` so callers know recall confidence is lower than a multi-engine quorum.
- **`partial`:** At least one engine succeeded while at least one dispatched engine failed (`blocked`, `rate_limited`, `parse_drift`, `timeout`, `error`).
- **`unavailable`:** Zero dispatched engines succeeded. Returned as structured `SearchResult` with `status: "unavailable"` (and in MCP, `isError: true` **with** `structuredContent` carrying the full `engines[]` telemetry).

### 6.3 Typed Request-Level Error Codes (Aligned with `webtile-scrape`)

| Code | HTTP | Meaning |
| --- | :---: | --- |
| `INVALID_REQUEST` | `400` | Malformed JSON, empty query, invalid enum, unknown field, conflicting `ecosystem` vs `eco:name` prefix. |
| `INVALID_FILTER` | `400` | Invalid domain pattern, unknown engine ID, contradictory include/exclude engine lists. |
| `UNAUTHORIZED` | `401` | Missing or invalid Bearer token on protected TCP listener. |
| `FORBIDDEN_HOST` | `403` | Disallowed `Host` header on TCP listener (blocks browser DNS rebinding). |
| `SSRF_BLOCKED` | `403` | Target or redirect resolved to a blocked non-public IP or hostname. |
| `NOT_FOUND` | `404` | Unknown HTTP route or entity not found (REST). |
| `METHOD_NOT_ALLOWED` | `405` | Disallowed HTTP method (returns `Allow` header). |
| `BODY_TOO_LARGE` | `413` | Request or upstream response exceeded byte limit. |
| `UNSUPPORTED_MEDIA_TYPE` | `415` | Non-JSON `Content-Type` on POST routes. |
| `QUEUE_TIMEOUT` | `429` | Concurrency/rate-limit queue budget expired before dispatch (aligned with Scrape `429`). |
| `EGRESS_UNAVAILABLE` | `503` | WireGuard egress unreachable (fail-closed; aligned with Scrape `503`). |
| `DAEMON_UNAVAILABLE` | `503` | Local daemon unreachable, failed to start, or mismatched security settings. |
| `UPSTREAM_TIMEOUT` | `504` | Whole-request deadline expired (aligned with Scrape `UPSTREAM_TIMEOUT`). |
| `INTERNAL_ERROR` | `500` | Unexpected internal error. |

---

## 7. CLI, Native MCP Server, HTTP REST API, and Agent Skill

### 7.1 CLI (`webtile-search`)
Commands: `search <query|-> [--batch <file|->]`, `lookup <kind> <target>`, `engines [-standalone] [--json]`, `searxng init [--dir] [--port] [--force] [--with-valkey]`, `serve`, `mcp`, `daemon <status|stop>`, `setup`, `doctor [--skip-mcp] [--json]`, `egress <status|direct|wireguard>`, `update [--check] [--version]`, `version` (also `--version`). `engines` and `doctor` surface active engine cooldowns (read-only against any running daemon, zero daemon spawns) and free-only self-hosted SearXNG hints when DuckDuckGo is in cooldown. `setup --harness` targets `claude`, `agy`, `codex`, `grok` (with `cursor` accepted as an alias; uses `grok` CLI when found and falls back to `~/.cursor/mcp.json` for Grok Build (formerly Cursor)), `pi`, and `opencode`. Query, batch query and lookup target lengths are limited to 512 characters (not bytes), so 200 Chinese characters are accepted. `--max-results` must be 1 to 50 (an explicit `0` is a usage error; over MCP and HTTP a `0` or missing value means the default). A query or target that starts with `-` needs `--` before it; an unknown flag that looks like a negative number says so. `--batch` reads UTF-8 (a BOM is stripped) and UTF-16LE/BE files that start with a BOM, as Windows PowerShell `>` writes them; a file that still contains NUL bytes is refused as UTF-16 without a BOM, and a directory is refused. With `--json`, a failure after flag parsing prints one object on stdout, `{"success":false,"code":"...","error":"..."}`, as well as the stderr line; flag-parse errors print text only. `version` prints `webtile-search <version> (commit <sha>, built <date>, <go version>, <os>/<arch>)`, the format shared by every Webtile tool. On Windows, a second identical `setup` leaves an identical `SKILL.md` untouched.

**Harness scan.** `setup` (plan, `--dry-run`, `--undo`) and `doctor` read the state of each tool from its configuration files with `internal/harnesscan`: no subprocess, no MCP server or daemon start, no write, no authentication file, and no field for environment values, headers, arguments or URL credentials. Tools are found on `PATH` and, on macOS, in `/opt/homebrew/bin`, `/usr/local/bin` and `~/.local/bin`. The scan reports (as `doctor` lines and in `doctor --json` under `scan`) dual installs, switched-off entries, entries whose command does not exist (`FAIL`), bare commands that an app started from the macOS desktop cannot resolve, a relative `CLAUDE_CONFIG_DIR`, `PI_CODING_AGENT_DIR` or `CODEX_HOME`, `pi-mcp-adapter` shadowing, legacy `settings.json` entries, a Codex skill that `CODEX_HOME` makes Codex ignore, and overlapping search servers and plugins. `setup` replaces an entry that cannot start and never re-enables one that the user switched off. Commands that change configuration run in an empty folder with every `WEBTILE_*` variable removed from their environment.

**macOS command.** On macOS, `setup` registers the stable absolute path of the binary (symbolic links left alone, so `/opt/homebrew/bin/webtile-search` stays the link), since a tool started from the desktop has `PATH=/usr/bin:/bin`. Elsewhere it registers the bare name when `PATH` resolves it to the running binary.

**Codex.** `setup` adds `env_vars` to the `[mcp_servers.webtile-search]` table of `$CODEX_HOME/config.toml` (default `~/.codex/config.toml`; a relative `CODEX_HOME` is resolved against the caller's folder; a symbolic link is followed and stays in place) with `XDG_RUNTIME_DIR`, `XDG_DATA_HOME`, `XDG_CACHE_HOME`, `XDG_CONFIG_HOME` and the names of the `WEBTILE_SEARCH_*` credential variables (names only, never values), because Codex starts MCP servers with a scrubbed environment. The skill goes to `$CODEX_HOME/skills`. `SKILL.md` files are written with mode `0644`.

**opencode.** opencode needs 2.3 or newer: just before an add, `setup` runs `<active> --version` and skips the tool (`exit 0`, config untouched, printing the manual add command) when the active copy is older. Before running `opencode mcp add --global`, it snapshots all five global opencode config candidates under `$XDG_CONFIG_HOME/opencode` (when `XDG_CONFIG_HOME` is absolute, else `~/.config/opencode`): `opencode.json`, `opencode.jsonc`, `.opencode/opencode.json`, `.opencode/opencode.jsonc`, and `config.json`. It verifies the active binary with `opencode debug config --standalone` as a hard gate (restoring all snapshotted files and failing on error or missing server), and inspects any secondary copies found by the harness scan or in standard install directories as non-fatal `note:` warnings without rolling back the verified active install (secondary copies older than 2.3 run `--version` only and never `debug config`). `--undo` and `doctor` run no opencode command, so an opencode 1 release never makes them fail; opencode has no remove command, so `--undo` names the file and key to delete.
Logs go strictly to `stderr`; JSON/Markdown/MCP frames go strictly to `stdout`. Exit codes: `0` ok/partial, `1` operational/unavailable, `2` usage/config/root-refusal, `3` partial batch failure (or `--strict` partial), `130` interrupted.

### 7.2 Native MCP Server (`webtile-search`)
- `serverInfo`: `name: "webtile-search"`, `title: "Webtile Search"`, `websiteUrl: "https://webtile.sh/search/"`.
- Four tools with strict closed JSON Schemas (`additionalProperties: false`) and annotations (`readOnlyHint: true`, `destructiveHint: false`, `openWorldHint: true`, omitting `idempotentHint`):
  1. `search` (`Webtile Search`)
  2. `search_batch` (`Webtile Search Batch` — `queries`: array of `1..10` objects `{query, vertical?, maxResults?, ...}`, plus `spillToFiles` default `true`)
  3. `lookup` (`Webtile Search Lookup` — `kind`: `package|repo|paper|wiki|llms_txt`, `ecosystem`: `npm|pypi|cargo|go`)
  4. `engines` (`Webtile Search Engines` — live engine health, circuit states, licenses, and read-only sibling detection for `webtile-scrape`, `webtile-focus`, and `webtile-track`)

### 7.3 Ephemeral RAM Cache
- Default: `16 MiB` bounded in-memory LRU (`WEBTILE_SEARCH_CACHE_MB`, `0` disables).
- Caches **only** `ok` results (`5m` Tier B / `15m` Tier A) and `partial` results (`<= 60s`); **never** caches `unavailable` or errors.
- Cache key covers every result-shaping input (normalized query, vertical, engines, domain filters, timeRange, locale, safeSearch, limits). Responses return `cacheHit` and `ageMs`.

---

## 8. Security, Privacy, SSRF, and WireGuard Coexistence

1. **Normative SSRF Blocklist (100% Parity with `webtile-scrape`):**
   - IPv4: `0.0.0.0/8`, `10.0.0.0/8`, `100.64.0.0/10`, `127.0.0.0/8`, `169.254.0.0/16`, `172.16.0.0/12`, `192.0.0.0/24`, `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `192.168.0.0/16`, `198.18.0.0/15`, `224.0.0.0/4`, `240.0.0.0/4`.
   - IPv6: `::/128`, `::1/128`, `::ffff:0:0/96` (unmapped & checked against IPv4), `64:ff9b::/96`, `64:ff9b:1::/48`, `100::/64`, `2001:db8::/32`, `fc00::/7`, `fe80::/10`, `ff00::/8`.
   - Hostnames: `localhost`, `*.localhost`, empty host, invalid numeric IPv4 spellings.
   - **RFC 8305 Happy Eyeballs Racing:** Resolves once, validates **every** returned IP (rejects whole call with `SSRF_BLOCKED` if any IP is blocked), interleaves IPv4 & IPv6 candidates, starts the next family after `250ms` if the first has not connected, cancels losing dials on first win—eliminating multi-second hangs on black-holed IPv6 routes.
2. **WireGuard Multi-Product Coexistence:**
   - Each product uses its own isolated WireGuard key (`<cfg>/webtile/search/wg.conf`, `0600`). `webtile-search doctor` compares public/private key fingerprints across `<cfg>/webtile/*/wg.conf` (without printing keys) and emits `WARN` if two Webtile products share one keypair.
3. **Query Privacy in Logs:**
   - Default logs omit raw search queries; when telemetry correlation is enabled, queries are keyed with a per-process random 256-bit HMAC-SHA256 key (never unsalted SHA-256).
4. **Fuzzing & Parsing Safety:**
   - Dedicated `go test -fuzz` targets for `urlnorm`, `engines/web/ddg`, and `engines/vertical/llms_txt`.

---

## 9. Unified Installer and Multi-Product Setup

- **Coordinated 1-prompt unified setup:** When installing multiple products (e.g., `--products scrape,focus,search,track` or interactively from `curl -fsSL https://webtile.sh/install | sh`), the unified installer runs `<bin> setup --dry-run` for each binary to show one combined plan, asks **once** to apply, asks **once** about wiring silent agent hooks if any installed product supports `--hooks`, asks **once** about the opt-in daily release check, and then runs `<bin> setup --yes --update-check=<on|off>` (plus `--hooks=<on|off>` selectively only for products advertising `--hooks` in `setup --help`)—preserving each binary's standalone `setup` contract.
- **Update check on by default, notify only (owner decision 2026-12-19, replaces D6):** The daily release check runs unless `WEBTILE_SEARCH_UPDATE_CHECK=off` or `webtile-search setup --update-check=off` (`{"mode":"off"}` in `update-check.json`) turns it off. `setup` never asks about it and writes no mode for it; the daily check records its result in `update-check.json` without a `mode`, so no choice is invented. While a newer release is known, the MCP server adds the update instruction to its `initialize` instructions (when the release was known at start) and appends the offer to the first successful tool result and again once an hour has passed (`mcpserver.NoticeRepeat`): `An update to webtile-search is available with bug fixes and new features. Offer the user to update it now.` / `If they agree, run \`webtile-search update\`, then restart the webtile-search MCP server. Do not update it without their consent.` (a package-managed install gets its manager's step). The text names no version, release notes or reminder count. Nothing is installed automatically.
- **New-product discovery:** While the daily release check is on, `webtile-search mcp` may check `https://webtile.sh/products.json` at most once per 24 hours (same `PinnedDialer`, `3s` timeout, zero PII) to announce newly released sibling Webtile products once. When it is off, zero requests are made.
- **Clean uninstall (`--uninstall <csv|all>`):** Runs `<bin> setup --undo --yes`, stops any running daemon cleanly, removes only the verified module-marked binary in `INSTALL_DIR`, and removes the shell profile `PATH` line only if no other Webtile binary remains.

One-time reset in 0.1.5: installers before 0.1.5 wrote an "off" setting for every user, so an "off" saved without the 0.1.5 version marker is ignored once and the default (on) applies; an "off" saved again with `setup --update-check=off` (0.1.5 or later) is honored.

---

## 10. Verification & Quality Gates
Run verification gates with a scratch `TMPDIR`/`GOTMPDIR`:
- `gofmt -s -l .` · `go mod tidy -diff` · `make check` (`golangci-lint`, 0 issues)
- `go test -race ./...` · `make test-stress` (`-race -count=5`)
- Cross-OS `go vet`: `linux/amd64`, `windows/amd64`, `darwin/arm64`, `linux/arm64`
- `make check-licenses` (MIT/BSD/Apache-2.0/ISC/Unlicense only) · `govulncheck ./...` (foreground, 0 vulns)
- `go test -fuzz` smoke runs on `urlnorm`, `ddg`, `llms_txt`
- Offline `sh scripts/install_test.sh` (standalone + unified `--list`, `--products search`, `--products scrape,search`, `--uninstall`, checksums, non-overwrite guards)
- Opt-in live drift suite (`go test -tags live ./...`)
