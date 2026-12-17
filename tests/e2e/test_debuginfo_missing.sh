#!/bin/bash
# E2E test: no debug file at all (issue #182).
# A stripped binary whose -debuginfo is not installed used to be traced with
# its exported symbols only, silently. Case A (control) installs the matching
# debuginfo; case B removes it. Expected in B: a stderr warning naming the
# build-id, install --strict refuses before writing anything, a plain install
# proceeds and the report carries a note.
# Run as root on openSUSE with funkoverage in PATH.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "$SCRIPT_DIR/lib_test_helpers.sh"
source "$SCRIPT_DIR/lib_funkdbgtest.sh"

MISSING_WARNING="no debug file for build-id"
MISSING_NOTE="no debuginfo, debug-only functions not traced"

# --- Prerequisites ---
header "Prerequisites"
require_root
require_funkoverage

# --- Setup ---
header "Setup"
setup_fixture 1
# shellcheck disable=SC2046
rpm -i $(version_rpms 1) || fail "installing version 1 packages failed"
[[ -f "$DEBUG_FILE" ]] || fail "debuginfo not installed at $DEBUG_FILE"
grep -q '\.symtab' <<<"$(readelf -S "$BINARY")" && fail "$BINARY is not stripped; the fixture proves nothing"
BIN_ID=$(build_id_of "$BINARY")
[[ -n "$BIN_ID" ]] || fail "$BINARY has no build-id"
pass "stripped funkdbgtest 1 installed with debuginfo, build-id $BIN_ID"

# --- Case A: matching debuginfo (control: no false positive) ---
header "Case A: debuginfo installed"
funkoverage enumerate "$BINARY" >"$WORKDIR/enum-a.out" 2>"$WORKDIR/enum-a.err" \
    || fail "enumerate failed: $(cat "$WORKDIR/enum-a.err")"
grep -q "$MISSING_WARNING" "$WORKDIR/enum-a.err" && fail "missing-debuginfo warning with debuginfo installed: $(cat "$WORKDIR/enum-a.err")"
grep -q " add_one\$" "$WORKDIR/enum-a.out" || fail "static function add_one not enumerated"
pass "debug-only functions enumerated, no warning"

funkoverage setup
funkoverage install --strict "$BINARY" 2>"$WORKDIR/strict-a.err" \
    || fail "install --strict refused a binary with matching debuginfo: $(cat "$WORKDIR/strict-a.err")"
funkoverage uninstall "$BINARY"
clean_coverage_data
pass "install --strict accepts matching debuginfo"

remove_packages '-debug(info|source)'
[[ ! -e "$DEBUG_FILE" ]] || fail "debuginfo still present after removal"
pass "debuginfo removed"

# --- Case B: no debug file ---
header "Case B: no debuginfo"
funkoverage enumerate "$BINARY" >"$WORKDIR/enum-b.out" 2>"$WORKDIR/enum-b.err" \
    || fail "enumerate failed: $(cat "$WORKDIR/enum-b.err")"
grep -q "$MISSING_WARNING $BIN_ID" "$WORKDIR/enum-b.err" \
    || fail "enumerate printed no missing-debuginfo warning with the build-id: $(cat "$WORKDIR/enum-b.err")"
grep -q " exported_sum\$" "$WORKDIR/enum-b.out" || fail "exported function no longer enumerated"
pass "enumerate warns, exported functions still enumerated"

BIN_SHA=$(sha256sum "$BINARY" | awk '{print $1}')
if funkoverage install --strict "$BINARY" >"$WORKDIR/strict-b.out" 2>"$WORKDIR/strict-b.err"; then
    fail "install --strict accepted a binary with no debuginfo"
fi
grep -q "$MISSING_WARNING" "$WORKDIR/strict-b.err" || fail "install --strict printed no missing-debuginfo warning"
[[ "$(sha256sum "$BINARY" | awk '{print $1}')" == "$BIN_SHA" ]] || fail "install --strict changed the binary"
[[ ! -e "/var/coverage/bin/$PKG" ]] || fail "install --strict left a safe copy behind"
if compgen -G "/var/coverage/data/${PKG}_*_functions.log" >/dev/null; then
    fail "install --strict wrote a functions log"
fi
pass "install --strict refused; binary unchanged, no functions log"

install_shim "$BINARY" 2>"$WORKDIR/install.err"
grep -q "$MISSING_WARNING" "$WORKDIR/install.err" || fail "install printed no missing-debuginfo warning"
pass "install without --strict proceeds with a warning"

"$BINARY" >"$WORKDIR/run.out" 2>&1 || fail "traced binary exited non-zero"
grep -q "funkdbgtest 1" "$WORKDIR/run.out" || fail "traced binary output unexpected: $(cat "$WORKDIR/run.out")"
pass "traced binary ran"

# --- Report ---
header "Coverage report"
OUT=$(generate_report)
REPORT_DIR=$(tail -n 1 <<<"$OUT")
grep -q "$MISSING_NOTE" <<<"$OUT" || fail "text report lacks the missing-debuginfo note"
pass "text report carries the missing-debuginfo note"
assert_min_called "*$PKG*" 1
remove_report_dir "$REPORT_DIR"

# --- Uninstall ---
header "Uninstall"
uninstall_and_verify "$BINARY"

echo ""
echo -e "${GREEN}ALL TESTS PASSED${NC} (debuginfo missing)"
