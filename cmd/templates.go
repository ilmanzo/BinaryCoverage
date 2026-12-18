package main

import (
	_ "embed"
)

//go:embed templates/detailed.html
var detailedHTMLTemplateStr string

//go:embed templates/aggregate.html
var aggregateHTMLTemplate string

const helpText = `funkoverage - binary function coverage via eBPF

Usage:
  funkoverage setup                        (alias: --setup)
      Validate eBPF environment (kernel ≥6.6, BTF). Run once as root.

  funkoverage install [--no-libs] [--strict[=main|all]] [--include RE] [--exclude RE] <binary...>
                                            (alias: -i, --install)
      Install shim for ELF binary (requires debug symbols). --strict (= main)
      aborts when the main binary has no debuginfo or when the debuginfo
      package does not match its build-id; --strict=all does the same for
      every traced library too. Library issues not covered by the mode still
      warn. "--strict all" works too; a binary named all or main needs ./all.

  funkoverage uninstall <binary...>        (alias: --uninstall)
      Restore original binary.

  funkoverage trace [--no-libs] [--include RE] [--exclude RE] <binary> [args...]
                                            (alias: -t, --trace)
      Run binary under tracing without permanent installation.

  funkoverage enumerate [--no-libs] [--include RE] [--exclude RE] <binary>
                                            (alias: -e, --enumerate)
      List all discoverable functions (debug utility).

  Filter flags:
    --include RE   Only trace functions whose demangled name matches regex
    --exclude RE   Skip functions whose demangled name matches regex
    Both can be combined: include is applied first, then exclude

  funkoverage report <inputdir|log1,log2> <outputdir> [--formats html,xml,txt]
                                            (alias: -r, --report)
      Generate coverage reports from log files.

  funkoverage version                      (alias: -v, --version)
  funkoverage help                         (alias: -h, --help)

Note: there is no short alias for uninstall ("-u" is reserved for the
"unwrap is renamed to uninstall" migration notice); use "uninstall" or
"--uninstall".

Environment variables:
  FUNKOVERAGE_SHIM   Path to funkoverage-shim binary (default: same dir as funkoverage)
  LOG_DIR            Coverage log directory (default: /var/coverage/data)
  SAFE_BIN_DIR       Original binary store (default: /var/coverage/bin)

Quick start:
  sudo funkoverage setup          # validate eBPF environment (once)
  sudo funkoverage install /usr/bin/myapp
  myapp --run-tests               # traced automatically by the shim
  funkoverage report /var/coverage/data /tmp/report
  sudo funkoverage uninstall /usr/bin/myapp
`
