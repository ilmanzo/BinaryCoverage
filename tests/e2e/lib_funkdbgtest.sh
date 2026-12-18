#!/bin/bash
# Shared funkdbgtest RPM fixture for the debuginfo e2e tests
# (test_debuginfo_mismatch.sh, test_debuginfo_missing.sh). Source after
# lib_test_helpers.sh; set WORKDIR before calling build_version.
#
# The package ships a main binary plus the shared library it links against
# (libfunkdbgtest.so.1), so the tests can tell --strict=main from
# --strict=all: the library's debuginfo can be missing while the main
# binary's is fine. Its build-id still differs per version (the build
# directory ends up in the debuginfo), so the mismatch test uses --no-libs.

PKG=funkdbgtest
BINARY=/usr/bin/$PKG
# shellcheck disable=SC2034 # used by the sourcing tests
DEBUG_FILE=/usr/lib/debug/usr/bin/$PKG.debug
# shellcheck disable=SC2034 # used by the sourcing tests
LIB=/usr/lib64/libfunkdbgtest.so.1
WORKDIR=""

# Removes installed funkdbgtest packages whose name matches the ERE $1 after
# the package name, e.g. '-debug(info|source)' for the debug packages only.
remove_packages() {
    local pkgs
    pkgs=$(rpm -qa | grep -E "^$PKG$1-[0-9]" || true)
    # shellcheck disable=SC2086
    [[ -z "$pkgs" ]] || rpm -e --nodeps $pkgs
}

cleanup() {
    [[ -e "/var/coverage/bin/$PKG" ]] && funkoverage uninstall "$BINARY" 2>/dev/null || true
    remove_packages '(-debuginfo|-debugsource)?' 2>/dev/null || true
    [[ -n "$WORKDIR" ]] && rm -rf "$WORKDIR"
    return 0
}
trap cleanup EXIT

# Fixture source; @VERSION@ is replaced so each build differs in content.
write_fixture_source() {
    sed "s/@VERSION@/$1/" > "$2" <<'EOF'
#include <stdio.h>

#define VERSION "@VERSION@"

int lib_twice(int x);

static __attribute__((noinline)) int add_one(int x) { return x + 1; }
static __attribute__((noinline)) int mul_two(int x) { return x * 2; }
static __attribute__((noinline)) int sub_three(int x) { return x - 3; }
static __attribute__((noinline)) int fold_four(int x) { return add_one(mul_two(x)) - sub_three(x) + 4; }

__attribute__((noinline)) int exported_sum(int x) { return fold_four(x) + add_one(x); }

int main(int argc, char **argv) {
    (void)argv;
    printf("funkdbgtest %s %d\n", VERSION, exported_sum(argc) + lib_twice(argc));
    return 0;
}
EOF
}

# Library source: one version-independent file, so every funkdbgtest build
# links a library with the same code (its build-id still varies with the
# build directory, but within one installed version it always matches).
# lib_helper is static, hence debug-only: it vanishes from the enumeration
# when the library's debug file is gone.
write_lib_source() {
    cat > "$1" <<'EOF'
static __attribute__((noinline)) int lib_helper(int x) { return x * 3 + 1; }

__attribute__((noinline)) int lib_twice(int x) { return lib_helper(x) * 2; }
EOF
}

write_spec() {
    sed "s/@VERSION@/$1/" > "$WORKDIR/rpmbuild/SPECS/$PKG.spec" <<'EOF'
Name:           funkdbgtest
Version:        @VERSION@
Release:        1
Summary:        funkoverage debuginfo fixture
License:        GPL-2.0-or-later
Source0:        funkdbgtest.c
Source1:        libfunkdbgtest.c

%description
Test fixture for tests/e2e/test_debuginfo_*.sh. Not a real program.

%prep
%setup -q -c -T

%build
gcc -g -O0 -shared -fPIC -Wl,--build-id -Wl,-soname,libfunkdbgtest.so.1 -o libfunkdbgtest.so.1 %{SOURCE1}
gcc -g -O0 -rdynamic -Wl,--build-id -o funkdbgtest %{SOURCE0} -L. -l:libfunkdbgtest.so.1

%install
install -D -m 0755 funkdbgtest %{buildroot}%{_bindir}/funkdbgtest
install -D -m 0755 libfunkdbgtest.so.1 %{buildroot}%{_libdir}/libfunkdbgtest.so.1

%files
%{_bindir}/funkdbgtest
%{_libdir}/libfunkdbgtest.so.1

%post -p /sbin/ldconfig
%postun -p /sbin/ldconfig
EOF
}

# Builds the binary and debuginfo RPMs for one version.
build_version() {
    write_fixture_source "$1" "$WORKDIR/rpmbuild/SOURCES/funkdbgtest.c"
    write_spec "$1"
    if ! rpmbuild --define "_topdir $WORKDIR/rpmbuild" -bb "$WORKDIR/rpmbuild/SPECS/$PKG.spec" \
        >"$WORKDIR/build-$1.log" 2>&1; then
        tail -n 40 "$WORKDIR/build-$1.log"
        fail "rpmbuild of version $1 failed"
    fi
}

# RPMs of one version (main, debuginfo and debugsource).
version_rpms() {
    ls "$WORKDIR"/rpmbuild/RPMS/*/$PKG*-"$1"-*.rpm
}

# Prints the first build-id of an ELF file.
build_id_of() {
    readelf -n "$1" 2>/dev/null | awk '/Build ID:/ {print $3; exit}'
}

# Prints the debug file for $LIB's build-id as the build-id lookup resolves
# it (readlink -f follows the /usr/lib/debug/.build-id entry to the real
# file, so removing the result removes the debug data, not just a link).
# Prints nothing when $LIB has no build-id or its debug file is not installed.
lib_debug_file() {
    local id
    id=$(build_id_of "$LIB")
    [[ -n "$id" ]] || return 0
    readlink -f "/usr/lib/debug/.build-id/${id:0:2}/${id:2}.debug" 2>/dev/null || true
}

# Common setup: clean state, build the given versions into a fresh WORKDIR.
setup_fixture() {
    ensure_packages rpm-build gcc
    remove_packages '(-debuginfo|-debugsource)?'
    clean_coverage_data
    WORKDIR=$(mktemp -d /root/funkdbgtest.XXXXXX)
    mkdir -p "$WORKDIR/rpmbuild/SOURCES" "$WORKDIR/rpmbuild/SPECS"
    write_lib_source "$WORKDIR/rpmbuild/SOURCES/libfunkdbgtest.c"
    local v
    for v in "$@"; do build_version "$v"; done
}
