# Unified Webtile Installer Specification

All Webtile products share one install entrypoint so users and coding agents do not need separate installer URLs per tool:

- **macOS and Linux:** `curl -fsSL https://webtile.sh/install | sh` (source: [`scripts/webtile-install.sh`](../scripts/webtile-install.sh))
- **Windows (PowerShell 5.1 and 7):** `irm https://webtile.sh/install.ps1 | iex` (source: [`scripts/webtile-install.ps1`](../scripts/webtile-install.ps1))

Each repository also keeps its own standalone installer (`scripts/install.sh` and `scripts/install.ps1`) for single-product or pinned workflows.

---

## 1. Launch Prerequisites (B2)

Before advertising `https://webtile.sh/install` commands publicly:

1. Publish one canonical product catalog (`catalog.json`) and unified installer scripts (`webtile-install.sh`, `webtile-install.ps1`) in a public repo, pinned with published SHA-256 checksums.
2. Update `webtile-sh/website` so `https://webtile.sh/install` and `/install.ps1` serve the pinned unified script directly instead of a `302` redirect to `webtile-oss/scrape`'s standalone installer.
3. Publish `webtile-oss/search` `v0.1.0` release archives (`webtile-search_<ver>_<os>_<arch>.tar.gz` / `.zip`) and `checksums.txt`, plus Homebrew tap (`webtile-oss/tap/webtile-search`) and Scoop bucket (`webtile-oss/webtile-search`) entries.

---

## 2. Human Interactive Flow

When run in a terminal without `--products` (`-Products`):

1. The installer reads from the controlling terminal (`/dev/tty` on POSIX, interactive console on Windows) and displays the numbered product catalog (`scrape`, `focus`, `search`) plus `all`.
2. The user selects one or more products by number, product ID (`search`, `scrape,search`), or `all`.
3. Each selected release archive is downloaded over HTTPS and verified against its unique SHA-256 entry in `checksums.txt` before extraction.
4. `PATH` is updated at most once after all selected binaries are installed into `INSTALL_DIR` (`~/.local/bin` on POSIX, `%LOCALAPPDATA%\Programs\webtile` on Windows).
5. **Coordinated single preview + confirmation (Q5):** Across multiple installed products, the installer runs `<binary> setup --dry-run` for each binary to show one combined plan, asks **once** to apply setup, asks **once** about the opt-in daily release check (`[y/N]`, default off per D6), and then runs `<binary> setup --yes --update-check=<on|off>` per binary.

---

## 3. Agent and CI Non-Interactive Flow

When `--products` is omitted without a controlling terminal, the installer prints the product catalog and non-interactive examples, changes nothing, and exits `0`.

```sh
# List products
curl -fsSL https://webtile.sh/install | sh -s -- --list

# Install one or more products non-interactively (D6: update-check stays off unless --update-check=on)
curl -fsSL https://webtile.sh/install | sh -s -- --products search --yes
curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,search --yes --harness claude,codex
curl -fsSL https://webtile.sh/install | sh -s -- --all --yes --add-to-path

# Preview without modifying files
curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,search --dry-run

# Clean uninstall
curl -fsSL https://webtile.sh/install | sh -s -- --uninstall search --yes
```

### Flags Reference (`webtile-install.sh`)

| Flag | Effect |
| --- | --- |
| `--list` | Prints `id`, `binary`, `repo`, and `summary` for every catalog product and exits `0`. |
| `--products <csv\|all>` | Selects products to install (`search`, `scrape,search`, `all`). Rejects unknown IDs before downloading. |
| `--all` | Shortcut for `--products all`. |
| `--uninstall <csv\|all>` | Runs `<binary> setup --undo --yes`, removes only verified module-marked binaries in `INSTALL_DIR`, and removes the profile `PATH` line only when no other Webtile binary remains. |
| `--dir <path>` | Overrides `INSTALL_DIR`. |
| `--no-setup` | Installs binaries only; skips `<binary> setup`. |
| `--dry-run` | Previews install, uninstall, or setup without modifying files or downloading archives. |
| `--yes` | Applies changes without prompting. Does **not** silently enable daily update checks (D6). |
| `--update-check <on\|off>` | Explicitly enables or disables opt-in daily release checks. |
| `--add-to-path` / `--no-modify-path` | Controls login shell profile `PATH` updates. |
| `--harness <csv>` / `--allow-root` | Forwarded to `<binary> setup`. |

---

## 4. Product Catalog Schema

The unified installers match [`catalog.json`](../catalog.json) and `brand.Catalog()` in `internal/brand/brand.go`:

- `scrape` (`webtile-scrape`, `webtile-oss/scrape`)
- `focus` (`webtile-focus`, `webtile-oss/focus`)
- `search` (`webtile-search`, `webtile-oss/search`)

---

## 5. Security and Offline Testing

- **HTTPS-only downloads:** Enforced with `curl --proto '=https' --proto-redir '=https'` unless `BASE_URL` or `BASE_URL_<ID>` is set for offline tests or mirrors.
- **Unique SHA-256 verification:** Every archive must match exactly one line in `checksums.txt` before extraction.
- **Safe overwrite & uninstall guards:** Refuses root/Administrator without `ALLOW_ROOT=1`; refuses overwriting or removing directories, package-manager paths, symlinks, files owned by another UID, or files lacking the `github.com/<repo>` marker unless `FORCE=1`.
- **Offline test suite:** Run with a scratch `TMPDIR` (never `/tmp` or real `$HOME`):

```sh
TMPDIR=/path/to/scratch sh scripts/install_test.sh
```
