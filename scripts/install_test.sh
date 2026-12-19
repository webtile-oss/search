#!/bin/sh
# Offline test suite for scripts/install.sh and scripts/webtile-install.sh.
#
# Serves stub release tarballs (containing Go module ownership markers) and real SHA-256 checksums.txt
# over 127.0.0.1 on an ephemeral port using python3 -m http.server, strictly inside a mktemp
# directory under $TMPDIR (never /tmp or real $HOME).
set -eu

if ! command -v python3 >/dev/null 2>&1; then
  echo "install_test.sh: python3 is required" >&2
  exit 1
fi

if [ -z "${INSTALL_TEST_DETACHED:-}" ]; then
  INSTALL_TEST_DETACHED=1
  export INSTALL_TEST_DETACHED
  exec python3 -c 'import subprocess, sys; raise SystemExit(subprocess.call(["sh"] + sys.argv[1:], stdin=subprocess.DEVNULL, start_new_session=True))' "$0" "$@"
fi

cd -- "$(dirname -- "$0")/.." || { echo "install_test.sh: cannot enter repo root" >&2; exit 1; }

INSTALL_SCRIPT=${INSTALL_SCRIPT:-./scripts/install.sh}
UNIFIED_SCRIPT=${UNIFIED_SCRIPT:-./scripts/webtile-install.sh}
PS_UNIFIED_SCRIPT=${PS_UNIFIED_SCRIPT:-./scripts/webtile-install.ps1}
[ -f "$INSTALL_SCRIPT" ] || { echo "install_test.sh: missing $INSTALL_SCRIPT" >&2; exit 1; }
[ -f "$UNIFIED_SCRIPT" ] || { echo "install_test.sh: missing $UNIFIED_SCRIPT" >&2; exit 1; }
[ -f "catalog.json" ] || { echo "install_test.sh: missing catalog.json" >&2; exit 1; }
command -v curl >/dev/null 2>&1 || { echo "install_test.sh: curl is required" >&2; exit 1; }

if [ -z "${TMPDIR:-}" ]; then
  echo "install_test.sh: TMPDIR must be set (never writes to /tmp)" >&2
  exit 1
fi

WORK=$(mktemp -d -p "$TMPDIR" installtest.XXXXXX)
SERVER_PID=""
SPACE_DAEMON_PID=""
UPGRADE_DAEMON_PID=""
EXPLICIT_DAEMON_PID=""
SEARCH_ASSET=""
SEARCH_ASSET_V2=""
SCRAPE_ASSET=""
FOCUS_ASSET=""
TRACK_ASSET=""

rm_file() {
  if [ -e "$1" ] || [ -L "$1" ]; then
    rm -f -- "$1"
  fi
}

# cleanup removes only files and directories created by this test run (never rm -rf).
# shellcheck disable=SC2329 # cleanup runs from the EXIT trap.
cleanup() {
  if [ -n "$SPACE_DAEMON_PID" ]; then
    kill "$SPACE_DAEMON_PID" 2>/dev/null || true
    wait "$SPACE_DAEMON_PID" 2>/dev/null || true
  fi
  if [ -n "$EXPLICIT_DAEMON_PID" ]; then
    kill "$EXPLICIT_DAEMON_PID" 2>/dev/null || true
    wait "$EXPLICIT_DAEMON_PID" 2>/dev/null || true
  fi
  if [ -n "$UPGRADE_DAEMON_PID" ]; then
    kill "$UPGRADE_DAEMON_PID" 2>/dev/null || true
    wait "$UPGRADE_DAEMON_PID" 2>/dev/null || true
  fi
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  for f in \
    "$WORK/server.log" \
    "$WORK/out.log" \
    "$WORK/calls.log" \
    "$WORK/stage_search/webtile-search" \
    "$WORK/stage_search_v2/webtile-search" \
    "$WORK/stage_scrape/webtile-scrape" \
    "$WORK/stage_focus/webtile-focus" \
    "$WORK/stage_track/webtile-track" \
    "$WORK/multi/search/checksums.txt" \
    "$WORK/multi/search/${SEARCH_ASSET:-none}" \
    "$WORK/multi/search/${SEARCH_ASSET_V2:-none}" \
    "$WORK/multi/scrape/checksums.txt" \
    "$WORK/multi/scrape/${SCRAPE_ASSET:-none}" \
    "$WORK/multi/focus/checksums.txt" \
    "$WORK/multi/focus/${FOCUS_ASSET:-none}" \
    "$WORK/multi/track/checksums.txt" \
    "$WORK/multi/track/${TRACK_ASSET:-none}" \
    "$WORK/flat/checksums.txt" \
    "$WORK/flat/${SEARCH_ASSET:-none}" \
    "$WORK/flat/${SCRAPE_ASSET:-none}" \
    "$WORK/flat/${FOCUS_ASSET:-none}" \
    "$WORK/flat/${TRACK_ASSET:-none}" \
    "$WORK/release_bad/checksums.txt" \
    "$WORK/release_bad/${SEARCH_ASSET:-none}" \
    "$WORK/release_missing/checksums.txt" \
    "$WORK/release_missing/${SEARCH_ASSET:-none}" \
    "$WORK/fake_uname_os/uname" \
    "$WORK/fake_uname_arch/uname" \
    "$WORK/fake_id_root/id" \
    "$WORK/bin_nosetup/webtile-search" \
    "$WORK/bin_setup/webtile-search" \
    "$WORK/bin_path/webtile-search" \
    "$WORK/bin_nomod/webtile-search" \
    "$WORK/bin_bad/webtile-search" \
    "$WORK/bin_missing/webtile-search" \
    "$WORK/bin_foreign/webtile-search" \
    "$WORK/bin_symlink/webtile-search" \
    "$WORK/bin_symlink/target" \
    "$WORK/go/bin/webtile-search" \
    "$WORK/bin_root/webtile-search" \
    "$WORK/bin_root_ok/webtile-search" \
    "$WORK/bin_arch/webtile-search" \
    "$WORK/bin_refused/webtile-search" \
    "$WORK/bin_u_list/webtile-search" \
    "$WORK/bin_u_list/webtile-scrape" \
    "$WORK/bin_u_list/webtile-focus" \
    "$WORK/bin_u_list/webtile-track" \
    "$WORK/bin_u_search/webtile-search" \
    "$WORK/bin_u_search/webtile-scrape" \
    "$WORK/bin_u_both/webtile-search" \
    "$WORK/bin_u_both/webtile-scrape" \
    "$WORK/bin_u_all/webtile-search" \
    "$WORK/bin_u_all/webtile-scrape" \
    "$WORK/bin_u_all/webtile-focus" \
    "$WORK/bin_u_all/webtile-track" \
    "$WORK/bin_u_hooks/webtile-search" \
    "$WORK/bin_u_hooks/webtile-track" \
    "$WORK/bin_u_setup/webtile-search" \
    "$WORK/bin_u_setup/webtile-scrape" \
    "$WORK/bin_u_ver/webtile-search" \
    "$WORK/bin_u_ver/webtile-scrape" \
    "$WORK/bin_u_invalid/webtile-search" \
    "$WORK/bin_u_nonint/webtile-search" \
    "$WORK/bin_u_bad/webtile-search" \
    "$WORK/bin_u_foreign/webtile-search" \
    "$WORK/bin_u_foreign_exec_flag" \
    "$WORK/bin_u_uninst/webtile-search" \
    "$WORK/bin_u_uninst/webtile-scrape" \
    "$WORK/bin_u_gobin/go/bin/webtile-search" \
    "$WORK/bin_u_star/webtile-search" \
    "$WORK/bin_u_fifo/webtile-search" \
    "$WORK/bin space dir/webtile-search" \
    "$WORK/bin_u_upgrade/webtile-search" \
    "$WORK/space_stub/main.go" \
    "$WORK/home_setup/.profile" \
    "$WORK/home_setup/.bashrc" \
    "$WORK/home_path/.bashrc" \
    "$WORK/home_path/.bash_profile" \
    "$WORK/home_nomod/.bashrc" \
    "$WORK/home_nomod/.bash_profile" \
    "$WORK/home_u_setup/.bashrc" \
    "$WORK/home_u_setup/.bash_profile" \
    "$WORK/home_u_uninst/.bashrc" \
    "$WORK/home_u_uninst/.bash_profile" \
    "$WORK/home_u_sym/.bashrc" \
    "$WORK/home_u_sym/.bash_profile" \
    "$WORK/home_u_sym/real_profile" \
    "$WORK/home_u_perm/.bashrc" \
    "$WORK/home_u_perm/.bash_profile" \
    "$WORK/star_sums/checksums.txt" \
    "$WORK/star_sums/${SEARCH_ASSET:-none}" \
    "$WORK/home_root/.bashrc" \
    "$WORK/home_root/.bash_profile" \
    "$WORK/home_root/.profile"
  do
    rm_file "$f"
  done
  for d in \
    "$WORK/stage_search" \
    "$WORK/stage_search_v2" \
    "$WORK/stage_scrape" \
    "$WORK/stage_focus" \
    "$WORK/stage_track" \
    "$WORK/multi/search" \
    "$WORK/multi/scrape" \
    "$WORK/multi/focus" \
    "$WORK/multi/track" \
    "$WORK/multi" \
    "$WORK/flat" \
    "$WORK/release_bad" \
    "$WORK/release_missing" \
    "$WORK/fake_uname_os" \
    "$WORK/fake_uname_arch" \
    "$WORK/fake_id_root" \
    "$WORK/bin_nosetup" \
    "$WORK/bin_setup" \
    "$WORK/bin_path" \
    "$WORK/bin_nomod" \
    "$WORK/bin_bad" \
    "$WORK/bin_missing" \
    "$WORK/bin_foreign" \
    "$WORK/bin_symlink" \
    "$WORK/go/bin" \
    "$WORK/go" \
    "$WORK/bin_root" \
    "$WORK/bin_root_ok" \
    "$WORK/bin_arch" \
    "$WORK/bin_refused" \
    "$WORK/bin_u_list" \
    "$WORK/bin_u_search" \
    "$WORK/bin_u_both" \
    "$WORK/bin_u_all" \
    "$WORK/bin_u_hooks" \
    "$WORK/bin_u_upgrade" \
    "$WORK/bin_u_setup" \
    "$WORK/bin_u_ver" \
    "$WORK/bin_u_invalid" \
    "$WORK/bin_u_nonint" \
    "$WORK/bin_u_bad" \
    "$WORK/bin_u_foreign" \
    "$WORK/bin_u_uninst" \
    "$WORK/bin_u_gobin/go/bin" \
    "$WORK/bin_u_gobin/go" \
    "$WORK/bin_u_gobin" \
    "$WORK/bin_u_star" \
    "$WORK/bin_u_fifo" \
    "$WORK/bin space dir" \
    "$WORK/space_stub" \
    "$WORK/home_setup" \
    "$WORK/home_path" \
    "$WORK/home_nomod" \
    "$WORK/home_u_setup" \
    "$WORK/home_u_uninst" \
    "$WORK/home_u_sym" \
    "$WORK/home_u_perm" \
    "$WORK/star_sums" \
    "$WORK/home_root" \
    "$WORK"
  do
    if [ -d "$d" ]; then
      rmdir -- "$d" 2>/dev/null || true
    fi
  done
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fail() {
  printf 'install_test.sh: FAIL: %s\n' "$*" >&2
  exit 1
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{ print $1 }'
  else
    shasum -a 256 "$1" | awk '{ print $1 }'
  fi
}

case "$(uname -s)" in
  Linux)
    OS=linux
    BASH_PROFILE_NAME=".bashrc"
    ;;
  Darwin)
    OS=darwin
    BASH_PROFILE_NAME=".bash_profile"
    ;;
  *) fail "unsupported test host OS: $(uname -s)" ;;
esac

case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "unsupported test host arch: $(uname -m)" ;;
esac

VER="0.0.1-test"
VER_V2="0.2.0-test"
SEARCH_ASSET="webtile-search_${VER}_${OS}_${ARCH}.tar.gz"
SEARCH_ASSET_V2="webtile-search_${VER_V2}_${OS}_${ARCH}.tar.gz"
SCRAPE_ASSET="webtile-scrape_${VER}_${OS}_${ARCH}.tar.gz"
FOCUS_ASSET="webtile-focus_${VER}_${OS}_${ARCH}.tar.gz"
TRACK_ASSET="webtile-track_${VER}_${OS}_${ARCH}.tar.gz"

mkdir -p \
  "$WORK/stage_search" \
  "$WORK/stage_search_v2" \
  "$WORK/stage_scrape" \
  "$WORK/stage_focus" \
  "$WORK/stage_track" \
  "$WORK/multi/search" \
  "$WORK/multi/scrape" \
  "$WORK/multi/focus" \
  "$WORK/multi/track" \
  "$WORK/flat" \
  "$WORK/release_bad" \
  "$WORK/release_missing" \
  "$WORK/fake_uname_os" \
  "$WORK/fake_uname_arch" \
  "$WORK/fake_id_root" \
  "$WORK/bin_foreign" \
  "$WORK/bin_symlink" \
  "$WORK/go/bin" \
  "$WORK/bin_u_foreign" \
  "$WORK/home_setup" \
  "$WORK/home_path" \
  "$WORK/home_nomod" \
  "$WORK/home_u_setup" \
  "$WORK/home_u_uninst" \
  "$WORK/home_root"

make_stub() {
  ms_dest=$1
  ms_bin=$2
  ms_repo=$3
  ms_ver=$4
  ms_hooks=${5:-0}
  cat > "$ms_dest" <<EOF
#!/bin/sh
# marker: github.com/$ms_repo
case "\${1:-}" in
  version)
    printf '%s %s\n' "$ms_bin" "$ms_ver"
    exit 0
    ;;
  setup)
    shift
    if [ "\${1:-}" = "--help" ] || [ "\${1:-}" = "-h" ]; then
      printf 'Usage:\n  %s setup [flags]\n\nFlags:\n  -yes\n\tapply without prompting\n' "$ms_bin"
      if [ "$ms_hooks" = 1 ]; then
        printf '  -hooks string\n\twire silent hooks\n'
      fi
      exit 0
    fi
    if [ -n "\${SETUP_CALLS:-}" ]; then
      printf '%s setup' "$ms_bin" >> "\$SETUP_CALLS"
      for a in "\$@"; do
        printf ' [%s]' "\$a" >> "\$SETUP_CALLS"
      done
      printf '\n' >> "\$SETUP_CALLS"
    fi
    printf '%s setup ok\n' "$ms_bin"
    exit 0
    ;;
  *)
    printf '%s: unexpected args: %s\n' "$ms_bin" "\$*" >&2
    exit 2
    ;;
esac
EOF
  chmod 755 "$ms_dest"
}

make_stub "$WORK/stage_search/webtile-search" "webtile-search" "webtile-oss/search" "$VER" 0
make_stub "$WORK/stage_search_v2/webtile-search" "webtile-search" "webtile-oss/search" "$VER_V2" 0
make_stub "$WORK/stage_scrape/webtile-scrape" "webtile-scrape" "webtile-oss/scrape" "$VER" 0
make_stub "$WORK/stage_focus/webtile-focus" "webtile-focus" "webtile-oss/focus" "$VER" 0
make_stub "$WORK/stage_track/webtile-track" "webtile-track" "webtile-oss/track" "$VER" 1

tar -czf "$WORK/multi/search/$SEARCH_ASSET" -C "$WORK/stage_search" webtile-search
tar -czf "$WORK/multi/search/$SEARCH_ASSET_V2" -C "$WORK/stage_search_v2" webtile-search
tar -czf "$WORK/multi/scrape/$SCRAPE_ASSET" -C "$WORK/stage_scrape" webtile-scrape
tar -czf "$WORK/multi/focus/$FOCUS_ASSET" -C "$WORK/stage_focus" webtile-focus
tar -czf "$WORK/multi/track/$TRACK_ASSET" -C "$WORK/stage_track" webtile-track

SEARCH_SUM=$(sha256_file "$WORK/multi/search/$SEARCH_ASSET")
SEARCH_V2_SUM=$(sha256_file "$WORK/multi/search/$SEARCH_ASSET_V2")
SCRAPE_SUM=$(sha256_file "$WORK/multi/scrape/$SCRAPE_ASSET")
FOCUS_SUM=$(sha256_file "$WORK/multi/focus/$FOCUS_ASSET")
TRACK_SUM=$(sha256_file "$WORK/multi/track/$TRACK_ASSET")

{
  printf '%s  %s\n' "$SEARCH_SUM" "$SEARCH_ASSET"
  printf '%s  %s\n' "$SEARCH_V2_SUM" "$SEARCH_ASSET_V2"
} > "$WORK/multi/search/checksums.txt"
printf '%s  %s\n' "$SCRAPE_SUM" "$SCRAPE_ASSET" > "$WORK/multi/scrape/checksums.txt"
printf '%s  %s\n' "$FOCUS_SUM" "$FOCUS_ASSET" > "$WORK/multi/focus/checksums.txt"
printf '%s  %s\n' "$TRACK_SUM" "$TRACK_ASSET" > "$WORK/multi/track/checksums.txt"

cp "$WORK/multi/search/$SEARCH_ASSET" "$WORK/flat/$SEARCH_ASSET"
cp "$WORK/multi/scrape/$SCRAPE_ASSET" "$WORK/flat/$SCRAPE_ASSET"
cp "$WORK/multi/focus/$FOCUS_ASSET" "$WORK/flat/$FOCUS_ASSET"
cp "$WORK/multi/track/$TRACK_ASSET" "$WORK/flat/$TRACK_ASSET"
{
  printf '%s  %s\n' "$SEARCH_SUM" "$SEARCH_ASSET"
  printf '%s  %s\n' "$SCRAPE_SUM" "$SCRAPE_ASSET"
  printf '%s  %s\n' "$FOCUS_SUM" "$FOCUS_ASSET"
  printf '%s  %s\n' "$TRACK_SUM" "$TRACK_ASSET"
} > "$WORK/flat/checksums.txt"

# Tampered archive: flip 1 byte while keeping original SHA-256.
python3 - "$WORK/multi/search/$SEARCH_ASSET" "$WORK/release_bad/$SEARCH_ASSET" <<'PY'
import sys
with open(sys.argv[1], "rb") as f:
    data = bytearray(f.read())
data[-1] ^= 0x01
with open(sys.argv[2], "wb") as f:
    f.write(data)
PY
printf '%s  %s\n' "$SEARCH_SUM" "$SEARCH_ASSET" > "$WORK/release_bad/checksums.txt"

cp "$WORK/multi/search/$SEARCH_ASSET" "$WORK/release_missing/$SEARCH_ASSET"
printf '%s  webtile-search_%s_other_arch.tar.gz\n' "$SEARCH_SUM" "$VER" > "$WORK/release_missing/checksums.txt"

PYTHONUNBUFFERED=1 python3 -u -m http.server 0 --bind 127.0.0.1 --directory "$WORK" > "$WORK/server.log" 2>&1 &
SERVER_PID=$!

PORT=""
i=0
while [ "$i" -lt 50 ]; do
  if [ -s "$WORK/server.log" ]; then
    PORT=$(sed -n 's/.*port \([0-9][0-9]*\).*/\1/p' "$WORK/server.log" | head -n 1)
    if [ -n "$PORT" ]; then
      break
    fi
  fi
  sleep 0.1
  i=$((i + 1))
done
[ -n "$PORT" ] || fail "local http.server did not report a bound port"

BASE="http://127.0.0.1:$PORT"
SETUP_CALLS="$WORK/calls.log"
export SETUP_CALLS

# ---------------------------------------------------------------------------
# Part 0: catalog.json sync check against webtile-install.sh & webtile-install.ps1
# ---------------------------------------------------------------------------
python3 - "$UNIFIED_SCRIPT" "$PS_UNIFIED_SCRIPT" <<'PY'
import json, re, sys

with open("catalog.json", "r", encoding="utf-8") as f:
    cat = json.load(f)
products = cat["products"]

with open(sys.argv[1], "r", encoding="utf-8") as f:
    sh_text = f.read()
m = re.search(r"WEBTILE_CATALOG='\n(.*?)\n'", sh_text, re.S)
assert m, "WEBTILE_CATALOG block missing in webtile-install.sh"
sh_rows = [line.split("|") for line in m.group(1).strip().splitlines() if line.strip()]
assert len(sh_rows) == len(products), f"sh catalog count {len(sh_rows)} != catalog.json {len(products)}"
for row, prod in zip(sh_rows, products):
    assert row == [prod["id"], prod["binary"], prod["repo"], prod["summary"]], f"sh row mismatch: {row} vs {prod}"

with open(sys.argv[2], "r", encoding="utf-8") as f:
    ps_text = f.read()
for prod in products:
    for key in ("id", "binary", "repo", "summary"):
        assert prod[key] in ps_text, f"ps1 missing {prod[key]}"
PY

# ---------------------------------------------------------------------------
# Part 1: scripts/install.sh (standalone webtile-search installer)
# ---------------------------------------------------------------------------
: > "$SETUP_CALLS"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_nosetup" \
  HOME="$WORK/home_setup" SHELL=/bin/sh \
  sh "$INSTALL_SCRIPT" --no-setup > "$WORK/out.log" 2>&1 \
  || fail "case 1 (--no-setup) failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_nosetup/webtile-search" ] || fail "case 1 binary missing"
[ "$("$WORK/bin_nosetup/webtile-search" version)" = "webtile-search $VER" ] || fail "case 1 version mismatch"
[ ! -s "$SETUP_CALLS" ] || fail "case 1 ran setup despite --no-setup"

: > "$SETUP_CALLS"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_setup" \
  HOME="$WORK/home_setup" SHELL=/bin/sh \
  sh "$INSTALL_SCRIPT" --yes --harness claude,codex --dry-run > "$WORK/out.log" 2>&1 \
  || fail "case 2 (setup forwarding) failed: $(cat "$WORK/out.log")"
grep -qFx 'webtile-search setup [--yes] [--harness] [claude,codex] [--dry-run]' "$SETUP_CALLS" \
  || fail "case 2 unexpected setup args: $(cat "$SETUP_CALLS")"

PATH_LINE="export PATH=\"$WORK/bin_path:\$PATH\" # added by webtile-search install.sh"
for run in 1 2; do
  env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_path" \
    HOME="$WORK/home_path" SHELL=/bin/bash \
    sh "$INSTALL_SCRIPT" --add-to-path > "$WORK/out.log" 2>&1 \
    || fail "case 3a run $run failed: $(cat "$WORK/out.log")"
done
[ "$(grep -cFx -- "$PATH_LINE" "$WORK/home_path/$BASH_PROFILE_NAME")" = 1 ] || fail "case 3a duplicate PATH lines"

env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_nomod" \
  HOME="$WORK/home_nomod" SHELL=/bin/bash \
  sh "$INSTALL_SCRIPT" --no-modify-path > "$WORK/out.log" 2>&1 \
  || fail "case 3b failed: $(cat "$WORK/out.log")"
[ ! -e "$WORK/home_nomod/$BASH_PROFILE_NAME" ] || fail "case 3b modified profile despite --no-modify-path"

if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release_bad" INSTALL_DIR="$WORK/bin_bad" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 4 tampered archive unexpectedly succeeded"
fi
grep -qi 'SHA-256 mismatch' "$WORK/out.log" || fail "case 4 missing SHA-256 mismatch: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_bad/webtile-search" ] || fail "case 4 installed binary despite bad checksum"

if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release_missing" INSTALL_DIR="$WORK/bin_missing" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 5 missing checksum line unexpectedly succeeded"
fi
[ ! -e "$WORK/bin_missing/webtile-search" ] || fail "case 5 installed binary despite missing checksum"

printf '#!/bin/sh\necho foreign\n' > "$WORK/bin_foreign/webtile-search"
chmod 755 "$WORK/bin_foreign/webtile-search"
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_foreign" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 6a overwrote foreign binary without FORCE=1"
fi
env NO_SETUP=1 FORCE=1 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_foreign" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1 || fail "case 6b FORCE=1 failed"

printf '#!/bin/sh\necho target\n' > "$WORK/bin_symlink/target"
ln -s "$WORK/bin_symlink/target" "$WORK/bin_symlink/webtile-search"
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_symlink" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 7 replaced symlink without FORCE=1"
fi

if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/go/bin" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 8 installed into package-manager path"
fi

cat > "$WORK/fake_id_root/id" <<'SH'
#!/bin/sh
echo 0
SH
chmod 755 "$WORK/fake_id_root/id"
if PATH="$WORK/fake_id_root:$PATH" NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/search" INSTALL_DIR="$WORK/bin_root" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 9a root guard failed"
fi
: > "$SETUP_CALLS"
PATH="$WORK/fake_id_root:$PATH" ALLOW_ROOT=1 NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi/search" \
  INSTALL_DIR="$WORK/bin_root_ok" HOME="$WORK/home_root" SHELL=/bin/sh \
  sh "$INSTALL_SCRIPT" --yes > "$WORK/out.log" 2>&1 || fail "case 9b ALLOW_ROOT=1 failed"
grep -qFx 'webtile-search setup [--yes] [--allow-root]' "$SETUP_CALLS" || fail "case 9b missing --allow-root"

# ---------------------------------------------------------------------------
# Part 2: scripts/webtile-install.sh (unified installer)
# ---------------------------------------------------------------------------
env INSTALL_DIR="$WORK/bin_u_list" sh "$UNIFIED_SCRIPT" --list > "$WORK/out.log" 2>&1 || fail "case 10 --list failed"
for tok in scrape webtile-scrape focus webtile-focus search webtile-search track webtile-track; do
  grep -qF "$tok" "$WORK/out.log" || fail "case 10 --list missing $tok"
done

# Dry-run checks (zero network / zero disk mutations)
env HOME="$WORK/home_u_setup" sh "$UNIFIED_SCRIPT" --products search --dir "$WORK/bin_u_nonint" --dry-run > "$WORK/out.log" 2>&1 \
  || fail "case 11a --products search --dry-run failed: $(cat "$WORK/out.log")"
grep -qF 'would install webtile-search' "$WORK/out.log" || fail "case 11a unexpected dry-run output"
[ ! -e "$WORK/bin_u_nonint/webtile-search" ] || fail "case 11a wrote binary on dry-run"

env HOME="$WORK/home_u_setup" sh "$UNIFIED_SCRIPT" --products scrape,search --dir "$WORK/bin_u_nonint" --dry-run > "$WORK/out.log" 2>&1 \
  || fail "case 11b --products scrape,search --dry-run failed: $(cat "$WORK/out.log")"
grep -qF 'would install webtile-scrape' "$WORK/out.log" || fail "case 11b missing scrape"
grep -qF 'would install webtile-search' "$WORK/out.log" || fail "case 11b missing search"

# --products search --no-setup
env VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_search" \
  sh "$UNIFIED_SCRIPT" --products search --no-setup > "$WORK/out.log" 2>&1 || fail "case 12 failed"
[ -x "$WORK/bin_u_search/webtile-search" ] || fail "case 12 missing webtile-search"
[ ! -e "$WORK/bin_u_search/webtile-scrape" ] || fail "case 12 installed scrape unexpectedly"

# --products scrape,search --no-setup
env VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_both" \
  sh "$UNIFIED_SCRIPT" --products scrape,search --no-setup > "$WORK/out.log" 2>&1 || fail "case 13 failed"
[ -x "$WORK/bin_u_both/webtile-scrape" ] && [ -x "$WORK/bin_u_both/webtile-search" ] || fail "case 13 missing binary"

# --all --no-setup (flat layout)
env VERSION="$VER" BASE_URL="$BASE/flat" INSTALL_DIR="$WORK/bin_u_all" \
  sh "$UNIFIED_SCRIPT" --all --no-setup > "$WORK/out.log" 2>&1 || fail "case 14 --all failed"
[ -x "$WORK/bin_u_all/webtile-scrape" ] && [ -x "$WORK/bin_u_all/webtile-focus" ] && [ -x "$WORK/bin_u_all/webtile-search" ] && [ -x "$WORK/bin_u_all/webtile-track" ] \
  || fail "case 14 missing binary"

# Multi-product setup + single PATH update (--yes passes no --update-check: the check is on by default and only notifies)
: > "$SETUP_CALLS"
UNIFIED_PATH_LINE="export PATH=\"$WORK/bin_u_setup:\$PATH\" # added by webtile install"
env VERSION="$VER" BASE_URL="$BASE/multi" HOME="$WORK/home_u_setup" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --products scrape,search --dir "$WORK/bin_u_setup" --add-to-path --yes --harness claude > "$WORK/out.log" 2>&1 \
  || fail "case 15 multi setup failed: $(cat "$WORK/out.log")"
[ "$(grep -cFx -- "$UNIFIED_PATH_LINE" "$WORK/home_u_setup/$BASH_PROFILE_NAME")" = 1 ] || fail "case 15 PATH line count != 1"
grep -qFx 'webtile-scrape setup [--yes] [--harness] [claude]' "$SETUP_CALLS" || fail "case 15 missing scrape setup: $(cat "$SETUP_CALLS")"
grep -qFx 'webtile-search setup [--yes] [--harness] [claude]' "$SETUP_CALLS" || fail "case 15 missing search setup: $(cat "$SETUP_CALLS")"

# Per-product VERSION_SEARCH override
env NO_SETUP=1 VERSION_SEARCH="$VER_V2" VERSION_SCRAPE="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_ver" \
  sh "$UNIFIED_SCRIPT" --products scrape,search > "$WORK/out.log" 2>&1 || fail "case 16 VERSION_SEARCH failed"
[ "$("$WORK/bin_u_ver/webtile-search" version)" = "webtile-search $VER_V2" ] || fail "case 16 version mismatch"

# Unknown product rejection
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_invalid" \
  sh "$UNIFIED_SCRIPT" --products search,bogus > "$WORK/out.log" 2>&1; then
  fail "case 17 invalid product succeeded"
fi
grep -qi 'unknown product: bogus' "$WORK/out.log" || fail "case 17 missing error"
[ ! -e "$WORK/bin_u_invalid/webtile-search" ] || fail "case 17 installed despite invalid product"

# Checksum mismatch in unified installer
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release_bad" INSTALL_DIR="$WORK/bin_u_bad" \
  sh "$UNIFIED_SCRIPT" --products search > "$WORK/out.log" 2>&1; then
  fail "case 18 tampered archive succeeded"
fi
[ ! -e "$WORK/bin_u_bad/webtile-search" ] || fail "case 18 installed binary despite bad checksum"

# Uninstall --dry-run and real uninstall (PATH removed only when last Webtile binary removed)
env VERSION="$VER" BASE_URL="$BASE/multi" HOME="$WORK/home_u_uninst" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --products scrape,search --dir "$WORK/bin_u_uninst" --add-to-path --no-setup > "$WORK/out.log" 2>&1 \
  || fail "case 19 setup for uninstall failed"

: > "$SETUP_CALLS"
env HOME="$WORK/home_u_uninst" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_uninst" --dry-run > "$WORK/out.log" 2>&1 \
  || fail "case 19a --uninstall search --dry-run failed: $(cat "$WORK/out.log")"
grep -qF 'would run webtile-search setup --undo --yes and remove' "$WORK/out.log" || fail "case 19a dry-run output unexpected"
[ -x "$WORK/bin_u_uninst/webtile-search" ] || fail "case 19a dry-run deleted binary"
[ ! -s "$SETUP_CALLS" ] || fail "case 19a dry-run ran setup --undo"

UNINST_PATH_LINE="export PATH=\"$WORK/bin_u_uninst:\$PATH\" # added by webtile install"
env HOME="$WORK/home_u_uninst" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_uninst" --yes > "$WORK/out.log" 2>&1 \
  || fail "case 19b --uninstall search failed: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_u_uninst/webtile-search" ] || fail "case 19b search still exists"
[ -x "$WORK/bin_u_uninst/webtile-scrape" ] || fail "case 19b scrape removed"
grep -qFx 'webtile-search setup [--undo] [--yes]' "$SETUP_CALLS" || fail "case 19b setup --undo not called"
grep -Fqx -- "$UNINST_PATH_LINE" "$WORK/home_u_uninst/$BASH_PROFILE_NAME" || fail "case 19b removed PATH line while scrape still installed"

env HOME="$WORK/home_u_uninst" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --uninstall scrape --dir "$WORK/bin_u_uninst" --yes > "$WORK/out.log" 2>&1 \
  || fail "case 19c --uninstall scrape failed"
[ ! -e "$WORK/bin_u_uninst/webtile-scrape" ] || fail "case 19c scrape still exists"
if grep -Fqx -- "$UNINST_PATH_LINE" "$WORK/home_u_uninst/$BASH_PROFILE_NAME"; then
  fail "case 19c left PATH line after last Webtile binary removed"
fi

# Case 20a: --uninstall refuses /go/bin/ package-manager path without FORCE=1
mkdir -p "$WORK/bin_u_gobin/go/bin"
make_stub "$WORK/bin_u_gobin/go/bin/webtile-search" "webtile-search" "webtile-oss/search" "$VER"
if sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_gobin/go/bin" --yes > "$WORK/out.log" 2>&1; then
  fail "case 20a --uninstall removed /go/bin/ without FORCE=1"
fi
[ -x "$WORK/bin_u_gobin/go/bin/webtile-search" ] || fail "case 20a removed /go/bin/webtile-search"

# Case 20b: --uninstall with FORCE=1 on unmarked foreign executable deletes WITHOUT executing it
cat > "$WORK/bin_u_foreign/webtile-search" <<EOF
#!/bin/sh
echo executed > "$WORK/bin_u_foreign_exec_flag"
EOF
chmod 755 "$WORK/bin_u_foreign/webtile-search"
if sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_foreign" --yes > "$WORK/out.log" 2>&1; then
  fail "case 20b --uninstall removed unmarked foreign binary without FORCE=1"
fi
[ -e "$WORK/bin_u_foreign/webtile-search" ] || fail "case 20b deleted foreign binary without FORCE=1"
FORCE=1 sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_foreign" --yes > "$WORK/out.log" 2>&1 \
  || fail "case 20b FORCE=1 uninstall failed: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_u_foreign/webtile-search" ] || fail "case 20b FORCE=1 did not delete foreign binary"
[ ! -e "$WORK/bin_u_foreign_exec_flag" ] || fail "case 20b executed foreign unmarked binary during FORCE=1 uninstall!"

# Case 20c: symlinked shell profile is preserved as a symlink on PATH cleanup
mkdir -p "$WORK/home_u_sym"
printf '# existing profile\n' > "$WORK/home_u_sym/real_profile"
ln -s "$WORK/home_u_sym/real_profile" "$WORK/home_u_sym/$BASH_PROFILE_NAME"
env VERSION="$VER" BASE_URL="$BASE/multi" HOME="$WORK/home_u_sym" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --products search --dir "$WORK/bin_u_uninst" --add-to-path --no-setup > "$WORK/out.log" 2>&1 \
  || fail "case 20c install for symlink profile failed: $(cat "$WORK/out.log")"
SYM_PATH_LINE="export PATH=\"$WORK/bin_u_uninst:\$PATH\" # added by webtile install"
grep -Fqx -- "$SYM_PATH_LINE" "$WORK/home_u_sym/real_profile" || fail "case 20c did not append PATH line to symlink target"
env HOME="$WORK/home_u_sym" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_uninst" --yes > "$WORK/out.log" 2>&1 \
  || fail "case 20c uninstall failed: $(cat "$WORK/out.log")"
[ -L "$WORK/home_u_sym/$BASH_PROFILE_NAME" ] || fail "case 20c clobbered symlinked shell profile!"
if grep -Fqx -- "$SYM_PATH_LINE" "$WORK/home_u_sym/real_profile"; then
  fail "case 20c did not remove PATH line from symlinked shell profile"
fi
grep -Fqx -- '# existing profile' "$WORK/home_u_sym/real_profile" || fail "case 20c lost existing profile content"

# Case 21: GNU binary-mode '*' prefix in checksums.txt is accepted
mkdir -p "$WORK/star_sums"
cp "$WORK/multi/search/$SEARCH_ASSET" "$WORK/star_sums/$SEARCH_ASSET"
printf '%s *%s\n' "$SEARCH_SUM" "$SEARCH_ASSET" > "$WORK/star_sums/checksums.txt"
env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/star_sums" INSTALL_DIR="$WORK/bin_u_star" \
  sh "$UNIFIED_SCRIPT" --products search > "$WORK/out.log" 2>&1 \
  || fail "case 21 '*' checksum prefix failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_u_star/webtile-search" ] || fail "case 21 binary missing"

# Case 22: preserve 0600 shell profile permissions under umask 0022 on uninstall PATH cleanup
mkdir -p "$WORK/home_u_perm"
printf '# private profile\n' > "$WORK/home_u_perm/$BASH_PROFILE_NAME"
chmod 600 "$WORK/home_u_perm/$BASH_PROFILE_NAME"
(
  umask 0022
  env VERSION="$VER" BASE_URL="$BASE/multi" HOME="$WORK/home_u_perm" SHELL=/bin/bash \
    sh "$UNIFIED_SCRIPT" --products search --dir "$WORK/bin_u_uninst" --add-to-path --no-setup > "$WORK/out.log" 2>&1 \
    || fail "case 22 install failed: $(cat "$WORK/out.log")"
  env HOME="$WORK/home_u_perm" SHELL=/bin/bash \
    sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_uninst" --yes > "$WORK/out.log" 2>&1 \
    || fail "case 22 uninstall failed: $(cat "$WORK/out.log")"
)
PERM_MODE=$(python3 -c 'import os, stat, sys; print(oct(stat.S_IMODE(os.stat(sys.argv[1]).st_mode)))' "$WORK/home_u_perm/$BASH_PROFILE_NAME")
[ "$PERM_MODE" = "0o600" ] || fail "case 22 changed 0600 profile mode to $PERM_MODE under umask 0022"
grep -Fqx -- '# private profile' "$WORK/home_u_perm/$BASH_PROFILE_NAME" || fail "case 22 lost existing profile content"

# Case 23: stop_daemon_for_bin stops a daemon installed in a directory path containing spaces
if command -v go >/dev/null 2>&1; then
  mkdir -p "$WORK/space_stub" "$WORK/bin space dir"
  cat > "$WORK/space_stub/main.go" <<'GOEOF'
package main

import (
	"os"
	"time"
)

var marker = "github.com/webtile-oss/search"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		time.Sleep(30 * time.Second)
	}
	if len(os.Args) > 1 && os.Args[1] == "marker" {
		println(marker)
	}
}
GOEOF
  go build -o "$WORK/bin space dir/webtile-search" "$WORK/space_stub/main.go"
  "$WORK/bin space dir/webtile-search" serve --listen off >/dev/null 2>&1 &
  SPACE_DAEMON_PID=$!
  sleep 0.1
  kill -0 "$SPACE_DAEMON_PID" 2>/dev/null || fail "case 23 test daemon failed to start"
  env HOME="$WORK/home_u_perm" SHELL=/bin/bash \
    sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin space dir" --yes --no-modify-path > "$WORK/out.log" 2>&1 \
    || fail "case 23 uninstall failed: $(cat "$WORK/out.log")"
  i=0
  while [ "$i" -lt 20 ]; do
    if ! kill -0 "$SPACE_DAEMON_PID" 2>/dev/null; then
      break
    fi
    sleep 0.05
    i=$((i + 1))
  done
  if kill -0 "$SPACE_DAEMON_PID" 2>/dev/null; then
    fail "case 23 stop_daemon_for_bin did not stop daemon in path with spaces"
  fi
  SPACE_DAEMON_PID=""
fi

# Case 27: installing over a binary stops its running daemon, so the update takes effect
if command -v go >/dev/null 2>&1; then
  mkdir -p "$WORK/bin_u_upgrade"
  go build -o "$WORK/bin_u_upgrade/webtile-search" "$WORK/space_stub/main.go"
  "$WORK/bin_u_upgrade/webtile-search" serve --listen off --socket "$WORK/bin_u_upgrade/d.sock" --auto-started >/dev/null 2>&1 &
  UPGRADE_DAEMON_PID=$!
  # An explicitly started serve of the same binary must survive the install.
  "$WORK/bin_u_upgrade/webtile-search" serve --listen 127.0.0.1:4299 >/dev/null 2>&1 &
  EXPLICIT_DAEMON_PID=$!
  sleep 0.1
  kill -0 "$UPGRADE_DAEMON_PID" 2>/dev/null || fail "case 27 test daemon failed to start"
  env VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_upgrade" \
    sh "$UNIFIED_SCRIPT" --products search --no-setup > "$WORK/out.log" 2>&1 \
    || fail "case 27 upgrade install failed: $(cat "$WORK/out.log")"
  grep -qF 'stopped 1 running webtile-search daemon process(es) from the previous version' "$WORK/out.log" \
    || fail "case 27 missing stop notice: $(cat "$WORK/out.log")"
  i=0
  while [ "$i" -lt 20 ] && kill -0 "$UPGRADE_DAEMON_PID" 2>/dev/null; do
    sleep 0.05
    i=$((i + 1))
  done
  if kill -0 "$UPGRADE_DAEMON_PID" 2>/dev/null; then
    fail "case 27 install did not stop the old daemon"
  fi
  UPGRADE_DAEMON_PID=""
  kill -0 "$EXPLICIT_DAEMON_PID" 2>/dev/null || fail "case 27 install stopped an explicitly started serve"
  grep -qF "note: an explicitly started \"webtile-search serve\" (pid $EXPLICIT_DAEMON_PID) still runs the previous version" "$WORK/out.log" \
    || fail "case 27 missing explicit-serve note: $(cat "$WORK/out.log")"
  kill "$EXPLICIT_DAEMON_PID" 2>/dev/null || true
  wait "$EXPLICIT_DAEMON_PID" 2>/dev/null || true
  EXPLICIT_DAEMON_PID=""
  # A fresh install with no daemon prints no stop notice.
  env VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_upgrade" \
    sh "$UNIFIED_SCRIPT" --products search --no-setup > "$WORK/out.log" 2>&1 || fail "case 27 reinstall failed"
  if grep -qF 'stopped ' "$WORK/out.log"; then
    fail "case 27 printed a stop notice without a daemon: $(cat "$WORK/out.log")"
  fi
fi

# Case 24: FIFO at dest does not hang grep during --uninstall
mkdir -p "$WORK/bin_u_fifo"
mkfifo "$WORK/bin_u_fifo/webtile-search"
if sh "$UNIFIED_SCRIPT" --uninstall search --dir "$WORK/bin_u_fifo" --yes > "$WORK/out.log" 2>&1; then
  fail "case 24 --uninstall removed FIFO without FORCE=1"
fi
[ -p "$WORK/bin_u_fifo/webtile-search" ] || fail "case 24 unexpectedly removed FIFO"

# Case 25: invalid --hooks value is rejected before downloading
if sh "$UNIFIED_SCRIPT" --products track --yes --hooks bogus --dry-run > "$WORK/out.log" 2>&1; then
  fail "case 25 accepted invalid --hooks value"
fi
grep -qF -- '--hooks must be on or off' "$WORK/out.log" || fail "case 25 missing error: $(cat "$WORK/out.log")"

# Case 26: selective --hooks forwarding skips products without hook support
: > "$SETUP_CALLS"
env VERSION="$VER" BASE_URL="$BASE/multi" HOME="$WORK/home_u_setup" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --products search,track --dir "$WORK/bin_u_hooks" --no-modify-path --yes --hooks on --harness grok > "$WORK/out.log" 2>&1 \
  || fail "case 26 selective --hooks failed: $(cat "$WORK/out.log")"
grep -qFx 'webtile-search setup [--yes] [--harness] [grok]' "$SETUP_CALLS" \
  || fail "case 26 webtile-search should not receive --hooks: $(cat "$SETUP_CALLS")"
grep -qFx 'webtile-track setup [--yes] [--harness] [grok] [--hooks=on]' "$SETUP_CALLS" \
  || fail "case 26 webtile-track should receive --hooks=on: $(cat "$SETUP_CALLS")"

# Case 27: an explicit --update-check reaches setup unchanged, and only then
: > "$SETUP_CALLS"
env VERSION="$VER" BASE_URL="$BASE/multi" HOME="$WORK/home_u_setup" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --products search --dir "$WORK/bin_u_uc" --no-modify-path --yes --update-check off --harness claude > "$WORK/out.log" 2>&1 \
  || fail "case 27 --update-check off failed: $(cat "$WORK/out.log")"
grep -qFx 'webtile-search setup [--yes] [--update-check=off] [--harness] [claude]' "$SETUP_CALLS" \
  || fail "case 27 webtile-search should receive --update-check=off: $(cat "$SETUP_CALLS")"

echo "install_test.sh: ALL CASES PASSED"
