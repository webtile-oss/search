# Security Policy

## Security Model Overview

`webtile-search` queries external search APIs and public web endpoints on behalf of local AI agents and developers, and handles untrusted response bodies, redirect URLs, and query parameters.

Core security invariants (detailed in [`docs/SPEC.md`](docs/SPEC.md)):

1. **SSRF defense-in-depth:** Every outbound HTTP request and redirect hop uses atomic single-resolve IP pinning (`PinnedDialer`) with RFC 8305 Happy Eyeballs racing. Private, loopback, link-local, CGNAT (`100.64.0.0/10`), multicast, cloud-metadata (`169.254.169.254`), and IPv4-mapped IPv6 equivalents are blocked by default. Every engine enforces a fixed host allowlist and refuses off-host redirects.
2. **Loopback and socket isolation:** Auto-started Unix daemons bind a `0600` Unix domain socket (`$XDG_RUNTIME_DIR/webtile/search/daemon.sock`) with `--listen off`. Non-loopback TCP listeners, and loopback TCP listeners with paid BYOK keys configured, require `--auth-token` / `WEBTILE_SEARCH_AUTH_TOKEN`.
3. **Credentials & environment hygiene:** `credentials.toml` must be a regular `0600` file (symlinks and loose modes are refused). `WEBTILE_*` environment variables are scrubbed before spawning any child subprocess.
4. **Query & update privacy:** Default logs omit raw search queries. Daily release checks and sibling-product discovery (`https://api.github.com/repos/webtile-oss/search/releases/latest` and `https://webtile.sh/products.json`, at most once a day each, with no credentials, identifiers or usage data) are **on** by default and only notify; nothing is installed without the user's consent. `WEBTILE_SEARCH_UPDATE_CHECK=off` or `webtile-search setup --update-check=off` turns them off, and then they make zero outbound network calls.
5. **Fail-closed WireGuard egress:** With `--egress wireguard`, traffic routes through a userspace `wireguard-go` tunnel with per-product keys (`<config>/webtile/search/wg.conf`, `0600`) and fails closed if the tunnel is unreachable.

---

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

1. Use **GitHub Private Vulnerability Reporting** under the repository's **Security -> Advisories -> Report a vulnerability** tab, or email `hello@webtile.sh`.
2. Include a clear description of the vulnerability, reproduction steps or a minimal proof of concept, affected version/commit, and potential impact.

Expected response targets:
- Acknowledgment within 72 hours.
- Triage and remediation timeline within 7 days for confirmed high/critical issues.

---

## Supported Versions

During pre-1.0 development, security fixes are applied to `main` and the latest tagged release.
