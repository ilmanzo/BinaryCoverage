#!/bin/bash
# E2E test: no debug file at all (issue #182).
# A stripped binary whose -debuginfo is not installed used to be traced with
# its exported symbols only, silently. Case A (control) installs the matching
# debuginfo; case L removes only the shared library's debug file, where bare
# --strict (= main) must still install but --strict=all must refuse; case B
# removes the whole -debuginfo. Expected in B: a stderr warning naming the
# build-id, install --strict and --strict=all refuse before writing anything,
# a plain install proceeds and the report carries a note.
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

funkoverage install --strict=all "$BINARY" 2>"$WORKDIR/strict-all-a.err" \
    || fail "install --strict=all refused a binary whose images all have matching debuginfo: $(cat "$WORKDIR/strict-all-a.err")"
funkoverage uninstall "$BINARY"
clean_coverage_data
pass "install --strict=all accepts matching debuginfo (main and library)"

# --- Case L: library without debuginfo (bare --strict still installs) ---
header "Case L: library without debuginfo"
LIB_ID=$(build_id_of "$LIB")
[[ -n "$LIB_ID" ]] || fail "$LIB has no build-id"
LIB_DEBUG=$(lib_debug_file)
[[ -n "$LIB_DEBUG" && -f "$LIB_DEBUG" ]] || fail "no debug file for $LIB (build-id $LIB_ID)"
rm -f "$LIB_DEBUG"
pass "removed library debuginfo $LIB_DEBUG"

funkoverage enumerate "$BINARY" >"$WORKDIR/enum-l.out" 2>"$WORKDIR/enum-l.err" \
    || fail "enumerate failed: $(cat "$WORKDIR/enum-l.err")"
grep -q "$MISSING_WARNING $LIB_ID" "$WORKDIR/enum-l.err" \
    || fail "enumerate printed no missing-debuginfo warning for the library: $(cat "$WORKDIR/enum-l.err")"
grep -q "$MISSING_WARNING $BIN_ID" "$WORKDIR/enum-l.err" \
    && fail "enumerate warned about the main binary, whose debuginfo is installed: $(cat "$WORKDIR/enum-l.err")"
pass "enumerate warns for the library only"

funkoverage install --strict "$BINARY" >"$WORKDIR/strict-l.out" 2>"$WORKDIR/strict-l.err" \
    || fail "install --strict refused a library-only debuginfo issue: $(cat "$WORKDIR/strict-l.err")"
grep -q "$MISSING_WARNING $LIB_ID" "$WORKDIR/strict-l.err" || fail "install --strict printed no library warning"
funkoverage uninstall "$BINARY"
clean_coverage_data
pass "install --strict accepts, warning about the library"

SHA_L=$(sha256sum "$BINARY" | awk '{print $1}')
# Space form on purpose: the CLI must read "all" as the mode, not a binary.
if funkoverage install --strict all "$BINARY" >"$WORKDIR/strict-all-l.out" 2>"$WORKDIR/strict-all-l.err"; then
    fail "install --strict=all accepted a library with no debuginfo"
fi
grep -q "$MISSING_WARNING $LIB_ID" "$WORKDIR/strict-all-l.err" || fail "install --strict=all printed no library warning"
[[ "$(sha256sum "$BINARY" | awk '{print $1}')" == "$SHA_L" ]] || fail "install --strict=all changed the binary"
[[ ! -e "/var/coverage/bin/$PKG" ]] || fail "install --strict=all left a safe copy behind"
if compgen -G "/var/coverage/data/${PKG}_*_functions.log" >/dev/null; then
    fail "install --strict=all wrote a functions log"
fi
pass "install --strict all refused; binary unchanged, no functions log"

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

if funkoverage install --strict=all "$BINARY" >"$WORKDIR/strict-all-b.out" 2>"$WORKDIR/strict-all-b.err"; then
    fail "install --strict=all accepted a binary with no debuginfo"
fi
grep -q "$MISSING_WARNING" "$WORKDIR/strict-all-b.err" || fail "install --strict=all printed no missing-debuginfo warning"
[[ ! -e "/var/coverage/bin/$PKG" ]] || fail "install --strict=all left a safe copy behind"
pass "install --strict=all also refused"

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
