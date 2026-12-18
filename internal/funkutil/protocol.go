package funkutil

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ianlancetaylor/demangle"
)

// The names below are the agreement between the two binaries and the report:
// the CLI and the shim write these logs and pass these environment variables,
// and cmd/report.go parses the logs back. They live in one place because the
// two sides are separate package mains, so a change on one side used to
// silently drop lines — or whole files — from the report instead of failing to
// build.
const (
	FunctionsLogSuffix = "_functions.log"
	CalledLogSuffix    = "_called.log"

	FuncPrefix   = "FUNC "
	CalledPrefix = "CALLED "

	EnvArg0       = "FUNKOVERAGE_ARG0"
	EnvBinaryName = "FUNKOVERAGE_BINARY_NAME"

	debugEnvVar = "FUNKOVERAGE_DEBUG"
)

// LogStem builds the shared prefix of one run's log files: directory, binary
// basename, and a timestamp that sorts chronologically and stays unique within
// a second. Both logs of a run are the stem plus FunctionsLogSuffix or
// CalledLogSuffix, which is what keeps them paired by the report.
func LogStem(dir, base string, t time.Time) string {
	return filepath.Join(dir, fmt.Sprintf("%s_%s_%d", base, t.Format("20060102-150405"), t.UnixNano()))
}

// Demangle applies C++/Rust demangling and strips version suffixes, the form
// every log line and every --include/--exclude match uses.
func Demangle(raw string) string {
	return demangle.Filter(StripVersion(raw))
}

// Debugf writes one line to stderr when FUNKOVERAGE_DEBUG is set. Shared so
// the CLI and the shim cannot disagree on the variable name; callers keep
// their own prefix, if any, in format.
func Debugf(format string, args ...any) {
	if os.Getenv(debugEnvVar) == "" {
		return
	}
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
