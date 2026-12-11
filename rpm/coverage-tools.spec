#
# spec file for package coverage-tools
#
# Copyright (c) 2026 SUSE LLC
#
# All modifications and additions to the file contributed by third parties
# remain the property of their copyright owners, unless otherwise agreed
# upon. The license for this file, and modifications and additions to the
# file, is the same license as for the pristine package itself (unless the
# license for the pristine package is not an Open Source License, in which
# case the license is the MIT License). An "Open Source License" is a
# license that conforms to the Open Source Definition (Version 1.9)
# published by the Open Source Initiative.

# Please submit bugfixes or comments via https://bugs.opensuse.org/

%define dname BinaryCoverage-%{version}
Name:           coverage-tools
Version:        0.8.7
Release:        0
Summary:        Tools to test binary coverage of different packages
License:        MIT AND BSD-3-Clause AND GPL-2.0-only
URL:            https://github.com/ilmanzo/BinaryCoverage
Source0:        %{dname}.tar.gz
Source1:        vendor.tar.gz
BuildRequires:  clang
BuildRequires:  go >= 1.27
BuildRequires:  pkgconfig
BuildRequires:  pkgconfig(libbpf)
# Runtime: setcap is invoked by `funkoverage install` to grant CAP_BPF /
# CAP_PERFMON / CAP_DAC_READ_SEARCH to each shim copy.
Requires:       libcap-progs
ExclusiveArch:  x86_64
# Kernel ≥6.6 is required at runtime for uprobe_multi. We do not enforce
# it via Requires (kernel package versioning varies), but `funkoverage
# setup` validates this at first run.

%description
funkoverage records function-level code coverage of any ELF binary using
the kernel's eBPF uprobe_multi facility. It installs a small Go shim in
place of the target binary; at runtime the shim attaches uprobes against
every enumerated function (via DWARF or .symtab/.dynsym), records the
first call of each via a kernel ringbuf, and writes a CALLED log used
to generate HTML / XML / text coverage reports.

%prep
%autosetup -n %{dname} -a1

%build
clang -O2 -g -Wall -target bpf -D__TARGET_ARCH_x86 -Icmd/shim_binary/bpf -I%{_includedir} -c cmd/shim_binary/bpf/tracer.bpf.c -o cmd/shim_binary/tracer_x86_bpfel.o
clang -O2 -g -Wall -target bpf -D__TARGET_ARCH_arm64 -Icmd/shim_binary/bpf -I%{_includedir} -c cmd/shim_binary/bpf/tracer.bpf.c -o cmd/shim_binary/tracer_arm64_bpfel.o
export GOFLAGS="-buildmode=pie -trimpath -mod=vendor"
go build -ldflags="-s -w -X main.versionString=%{version}" -o funkoverage      ./cmd/
go build -ldflags="-s -w" -o funkoverage-shim ./cmd/shim_binary/

%check
%if 0%{?suse_version} < 1600
# On SLE 15 the fixture's stripped and debug files place the exec
# segment at the same file offset, so the fixture check fails.
go test -skip '^TestSymbolFileOffsets$' ./...
%else
go test ./...
%endif

%install
mkdir -p %{buildroot}%{_bindir}
mkdir -p %{buildroot}%{_libdir}/coverage-tools

install -m 0755 funkoverage      %{buildroot}%{_bindir}/funkoverage
install -m 0755 funkoverage-shim %{buildroot}%{_libdir}/coverage-tools/funkoverage-shim

%files
%license LICENSE
%doc README.md
%{_bindir}/funkoverage
%{_libdir}/coverage-tools/

%changelog