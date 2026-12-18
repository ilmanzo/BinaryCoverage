#!/bin/bash
# E2E test: debuginfo build-id mismatch (issue #180).
# Reproduces the o3 case: the installed binary is newer than its -debuginfo
# package. Two builds of one fixture are packaged. Case A installs v2 with its
# matching debuginfo; case B installs v2 with the v1 debuginfo, which the
# name-based .gnu_debuglink lookup still finds.
# Run as root on openSUSE with funkoverage in PATH.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "$SCRIPT_DIR/lib_test_helpers.sh"
source "$SCRIPT_DIR/lib_funkdbgtest.sh"

# --- Prerequisites ---
header "Prerequisites"
require_root
require_funkoverage

# --- Setup ---
header "Setup"
setup_fixture 1 2
pass "built funkdbgtest versions 1 and 2"

# --- Case A: matching debuginfo ---
header "Case A: v2 binary with v2 debuginfo (control)"
# shellcheck disable=SC2046
rpm -i $(version_rpms 2) || fail "installing version 2 packages failed"
[[ -f "$DEBUG_FILE" ]] || fail "debuginfo not installed at $DEBUG_FILE"

funkoverage enumerate --no-libs "$BINARY" >"$WORKDIR/enum-a.out" 2>"$WORKDIR/enum-a.err" \
    || fail "enumerate of matching build failed: $(cat "$WORKDIR/enum-a.err")"
grep -q "build-id" "$WORKDIR/enum-a.err" && fail "build-id warning for matching debuginfo: $(cat "$WORKDIR/enum-a.err")"
for fn in add_one mul_two sub_three fold_four; do
    grep -q " $fn\$" "$WORKDIR/enum-a.out" || fail "static function $fn not enumerated"
done
pass "static functions enumerated, no build-id warning"

remove_packages '-debug(info|source)'
[[ ! -e "$DEBUG_FILE" ]] || fail "debuginfo still present after removal"
pass "debuginfo removed"

# --- Case B: v2 binary with v1 debuginfo ---
header "Case B: v2 binary with v1 debuginfo (mismatch)"
# shellcheck disable=SC2046
rpm -i --nodeps $(version_rpms 1 | grep debuginfo) || fail "installing version 1 debuginfo failed"
[[ -f "$DEBUG_FILE" ]] || fail "v1 debuginfo not installed at $DEBUG_FILE"

BIN_ID=$(build_id_of "$BINARY")
DBG_ID=$(build_id_of "$DEBUG_FILE")
[[ -n "$BIN_ID" && -n "$DBG_ID" && "$BIN_ID" != "$DBG_ID" ]] \
    || fail "expected distinct build-ids (binary=$BIN_ID debug=$DBG_ID)"
pass "binary build-id $BIN_ID differs from debug build-id $DBG_ID"

funkoverage enumerate --no-libs "$BINARY" >"$WORKDIR/enum-b.out" 2>"$WORKDIR/enum-b.err" \
    || fail "enumerate of mismatched build failed: $(cat "$WORKDIR/enum-b.err")"
grep -q "build-id" "$WORKDIR/enum-b.err" || fail "no build-id warning for mismatched debuginfo"
grep -q "$BIN_ID" "$WORKDIR/enum-b.err" && grep -q "$DBG_ID" "$WORKDIR/enum-b.err" \
    || fail "warning does not name both build-ids: $(cat "$WORKDIR/enum-b.err")"
pass "enumerate warns on stderr with both build-ids"

BIN_SHA=$(sha256sum "$BINARY" | awk '{print $1}')
if funkoverage install --strict --no-libs "$BINARY" >"$WORKDIR/strict.out" 2>"$WORKDIR/strict.err"; then
    fail "install --strict accepted a mismatched debuginfo"
fi
grep -q "build-id" "$WORKDIR/strict.err" || fail "install --strict printed no build-id warning"
[[ "$(sha256sum "$BINARY" | awk '{print $1}')" == "$BIN_SHA" ]] || fail "install --strict changed the binary"
[[ ! -e "/var/coverage/bin/$PKG" ]] || fail "install --strict left a safe copy behind"
if compgen -G "/var/coverage/data/${PKG}_*_functions.log" >/dev/null; then
    fail "install --strict wrote a functions log"
fi
pass "install --strict refused; binary unchanged, no functions log"

install_shim --no-libs "$BINARY" 2>"$WORKDIR/install.err"
grep -q "build-id" "$WORKDIR/install.err" || fail "install printed no build-id warning"
pass "install without --strict proceeds with a warning"

"$BINARY" >"$WORKDIR/run.out" 2>&1 || fail "traced binary exited non-zero"
grep -q "funkdbgtest 2" "$WORKDIR/run.out" || fail "traced binary output unexpected: $(cat "$WORKDIR/run.out")"
pass "traced binary ran"

# --- Report ---
header "Coverage report"
OUT=$(generate_report)
REPORT_DIR=$(tail -n 1 <<<"$OUT")
grep -q "debuginfo build-id mismatch, debug-only functions not traced" <<<"$OUT" \
    || fail "text report lacks the build-id mismatch note"
pass "text report carries the mismatch note"
assert_min_called "*$PKG*" 1
remove_report_dir "$REPORT_DIR"

# --- Uninstall ---
header "Uninstall"
uninstall_and_verify "$BINARY"

echo ""
echo -e "${GREEN}ALL TESTS PASSED${NC} (debuginfo mismatch)"
