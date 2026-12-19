# Unified Webtile Installer Specification

All Webtile products share one install entrypoint so users and coding agents do not need separate installer URLs per tool:

- **macOS and Linux:** `curl -fsSL https://webtile.sh/install | sh` (source: [`scripts/webtile-install.sh`](../scripts/webtile-install.sh))
- **Windows (PowerShell 5.1 and 7):** `irm https://webtile.sh/install.ps1 | iex` (source: [`scripts/webtile-install.ps1`](../scripts/webtile-install.ps1))

Each repository also keeps its own standalone installer (`scripts/install.sh` and `scripts/install.ps1`) for single-product or pinned workflows.

---

## 1. Human Interactive Flow

When run in a terminal without `--products` (`-Products`):

1. The installer reads from the controlling terminal (`/dev/tty` on POSIX, interactive console on Windows) and displays the numbered product catalog (`scrape`, `focus`, `search`, `track`) plus `all`.
2. The user selects one or more products by number, product ID (`search`, `scrape,search`), or `all`.
3. Each selected release archive is downloaded over HTTPS and verified against its unique SHA-256 entry in `checksums.txt` before extraction.
4. `PATH` is updated at most once after all selected binaries are installed into `INSTALL_DIR` (`~/.local/bin` on POSIX, `%LOCALAPPDATA%\Programs\webtile` on Windows).
5. **Coordinated single preview + confirmation:** Across multiple installed products, the installer runs `<binary> setup --dry-run` for each binary to show one combined plan, asks **once** to apply setup, asks **once** about wiring silent agent hooks if any selected product supports `--hooks` (`[y/N]`), and then runs `<binary> setup --yes` (plus `--update-check=<on|off>` only when it was given, and `--hooks=<on|off>` only for products whose `setup --help` advertises `--hooks`).

---

## 2. Agent and CI Non-Interactive Flow

When `--products` is omitted without a controlling terminal, the installer prints the product catalog and non-interactive examples, changes nothing, and exits `0`.

Non-interactive examples for scripts and coding agents (the daily release check is on by default and only notifies; pass `--update-check=off` to turn it off):

- List products: `curl -fsSL https://webtile.sh/install | sh -s -- --list`
- Install Search only: `curl -fsSL https://webtile.sh/install | sh -s -- --products search --yes`
- Install multiple tools for selected harnesses: `curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,search --yes --harness claude,codex,grok`
- Install all four tools and update PATH: `curl -fsSL https://webtile.sh/install | sh -s -- --all --yes --add-to-path`
- Preview without modifying files: `curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,search --dry-run`
- Clean uninstall: `curl -fsSL https://webtile.sh/install | sh -s -- --uninstall search --yes`
- Windows PowerShell non-interactive: `& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products search -Yes`

### Flags Reference (`webtile-install.sh`)

| Flag | Effect |
| --- | --- |
| `--list` | Prints `id`, `binary`, `repo`, and `summary` for every catalog product and exits `0`. |
| `--products <csv\|all>` | Selects products to install (`search`, `scrape,search`, `all`). Rejects unknown IDs before downloading. |
| `--all` | Shortcut for `--products all`. |
| `--uninstall <csv\|all>` | Runs `<binary> setup --undo --yes`, stops running daemons for that binary, removes only verified module-marked binaries in `INSTALL_DIR`, and removes the profile `PATH` line only when no other Webtile binary remains. |
| `--dir <path>` | Overrides `INSTALL_DIR`. |
| `--no-setup` | Installs binaries only; skips `<binary> setup`. |
| `--dry-run` | Previews install, uninstall, or setup without modifying files or downloading archives. |
| `--yes` | Applies changes without prompting. |
| `--hooks <on\|off>` | Selectively forwards `--hooks=<on\|off>` only to products whose `setup --help` advertises `-hooks`/`--hooks` (such as `webtile-track`), skipping products without hook support cleanly. |
| `--update-check <on\|off>` | Sets the daily release check, which is on by default. It only notifies: the agent offers an update and installs nothing without the user's consent. Without this flag the installer writes no setting. |
| `--add-to-path` / `--no-modify-path` | Controls login shell profile `PATH` updates. |
| `--harness <csv>` / `--allow-root` | Forwarded to `<binary> setup` (`webtile-search` accepts both `grok` and `cursor` for multi-product compatibility). |

### Exit Codes and Summary Output

At the end of an install or setup run, the unified installer strips ANSI terminal escape codes from relayed `<binary> setup` output and prints a `Summary:` table of every selected product (`PRODUCT`, `INSTALL`, `SETUP`, plus per-harness columns when reported):

- `0`: all selected binaries installed and verified, and setup succeeded (or skipped cleanly).
- `1`: fatal install or uninstall failure (download, SHA-256 mismatch, extraction, or safety guard).
- `2`: usage error (invalid or conflicting flags, unknown product, refused root/Administrator, or non-interactive uninstall without `--yes`).
- `3`: partial setup failure (all selected binaries installed and verified cleanly, but one or more post-install `<binary> setup` steps exited non-zero).

---

## 3. Product Catalog Schema

The unified installers match [`catalog.json`](../catalog.json) and `brand.Catalog()` in `internal/brand/brand.go`:

- `scrape` (`webtile-scrape`, `webtile-oss/scrape`, default TCP port `4242`)
- `focus` (`webtile-focus`, `webtile-oss/focus`, default TCP port `4243`)
- `search` (`webtile-search`, `webtile-oss/search`, default TCP port `4244`)
- `track` (`webtile-track`, `webtile-oss/track`, default TCP port `4245`)

---

## 4. Security and Offline Testing

- **HTTPS-only downloads:** Enforced with `curl --proto '=https' --proto-redir '=https'` unless `BASE_URL` or `BASE_URL_<ID>` is set for offline tests or mirrors.
- **Unique SHA-256 verification:** Every archive must match exactly one line in `checksums.txt` before extraction.
- **Safe overwrite and uninstall guards:** Refuses root/Administrator without `ALLOW_ROOT=1`; refuses overwriting or removing directories, package-manager paths, symlinks, FIFOs, files owned by another UID, or files lacking the `github.com/<repo>` marker unless `FORCE=1` (and never executes unmarked files under `FORCE=1`).
- **Offline test suite:** Run with a scratch `TMPDIR` (never `/tmp` or real `$HOME`):

```sh
TMPDIR=/path/to/scratch sh scripts/install_test.sh
```
