package main

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"funkoverage/internal/funkutil"
)

// preservedModeBits are the mode bits that must survive a merge/copy/move so
// a shimmed binary's original privilege semantics (setuid tools, a
// group-writable setgid service binary, ...) keep working exactly as before
// instrumentation — losing them silently breaks the wrapped program's
// functionality, not just its coverage numbers.
const preservedModeBits = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// chownLike applies path's owner/group to match info, best-effort: requires
// root/CAP_CHOWN, and a failure (e.g. a non-root test run) must not be
// fatal — mode is what governs exec/setuid semantics, ownership is
// secondary fidelity (ls -l, rpm -V, and "nothing changes but the
// wrapping"). Callers MUST chown before the final chmod: a successful
// chown clears any setuid/setgid bit already on the file (the kernel does
// this to prevent ownership-change privilege tricks), so setting those
// bits must be the last step, not this one.
func chownLike(path string, info os.FileInfo) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = os.Chown(path, int(stat.Uid), int(stat.Gid))
	}
}

var globalDebugRoot = "/usr/lib/debug"

func isELF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	magic := make([]byte, 4)
	// io.ReadFull, not f.Read: a short file can return fewer than 4 bytes
	// with a nil error, which would otherwise compare the ELF magic against
	// a zero-padded buffer instead of correctly reporting "not ELF".
	if _, err := io.ReadFull(f, magic); err != nil {
		return false
	}
	return string(magic) == "\x7fELF"
}

// hasDebugInfo checks for embedded .debug_* sections or an external debug file
// (.build-id or .dwz-compressed layout).
func hasDebugInfo(path string) (bool, error) {
	f, err := elf.Open(path)
	if err != nil {
		return false, fmt.Errorf("failed to open elf: %w", err)
	}
	defer f.Close()

	if hasDebugSections(f) {
		return true, nil
	}

	// A rejected build-id mismatch still counts: install warns about it (or,
	// with --strict, fails) instead of refusing a binary whose debuginfo is
	// installed.
	debugPath, err := resolveDebugFile(path, path)
	_, mismatched := errors.AsType[*debugMismatchError](err)
	return debugPath != "" || mismatched, nil
}

// hasDebugSections reports whether f carries a non-empty embedded .debug_* or
// .zdebug_* section.
func hasDebugSections(f *elf.File) bool {
	for _, section := range f.Sections {
		if strings.HasPrefix(section.Name, ".debug_") || strings.HasPrefix(section.Name, ".zdebug_") {
			if section.Size > 0 {
				return true
			}
		}
	}
	return false
}

// debugStatus is what an image's debuginfo resolved to. The values are ordered
// worst-last so a merge over several functions logs keeps the more severe one.
type debugStatus uint8

const (
	debugOK debugStatus = iota
	debugMissing
	debugMismatch
)

// debugIssue is one image whose debuginfo is missing or was rejected, with
// everything its warning, functions-log marker and report note need.
type debugIssue struct {
	Status  debugStatus
	Image   string
	ImageID string // image build-id; empty when it has none
	Debug   string // mismatch only: the rejected debug file
	DebugID string // mismatch only: that file's build-id
	Lib     bool   // a library, not the main image
}

// Warning is the stderr line announcing the issue.
func (i *debugIssue) Warning() string {
	switch i.Status {
	case debugMismatch:
		return fmt.Sprintf("warning: %s: debug file %s has build-id %s, binary has %s; ignored, debug-only functions are not traced (install the matching debuginfo)",
			i.Image, i.Debug, i.DebugID, i.ImageID)
	case debugMissing:
		if i.ImageID == "" {
			return fmt.Sprintf("warning: %s: no debug file (no build-id); debug-only functions are not traced (install the matching debuginfo)", i.Image)
		}
		return fmt.Sprintf("warning: %s: no debug file for build-id %s; debug-only functions are not traced (install the matching debuginfo)", i.Image, i.ImageID)
	}
	return ""
}

// LogKeyword is the functions-log marker for the status, "" for debugOK.
func (s debugStatus) LogKeyword() string {
	switch s {
	case debugMissing:
		return "DEBUGINFO_MISSING"
	case debugMismatch:
		return "DEBUGINFO_MISMATCH"
	}
	return ""
}

// Note is the report's one-line explanation, "" for debugOK so the txt report
// and both HTML templates can print it unconditionally.
func (s debugStatus) Note() string {
	switch s {
	case debugMissing:
		return "no debuginfo, debug-only functions not traced"
	case debugMismatch:
		return "debuginfo build-id mismatch, debug-only functions not traced"
	}
	return ""
}

// mismatchDebugIssue converts resolveDebugFile's *debugMismatchError into a
// debugIssue; nil for any other error.
func mismatchDebugIssue(err error) *debugIssue {
	mm, ok := errors.AsType[*debugMismatchError](err)
	if !ok {
		return nil
	}
	return &debugIssue{Status: debugMismatch, Image: mm.Image, ImageID: mm.ImageID, Debug: mm.Debug, DebugID: mm.DebugID}
}

// missingDebugIssue returns a debugMissing issue for an image left with no
// external debug file and none of its own to lose: no non-empty
// .debug_*/.zdebug_* section and no .symtab. Such an image is enumerated from its
// .dynsym alone, so its internal functions vanish without a word unless the
// install says so.
func missingDebugIssue(path, debugPath string) *debugIssue {
	if debugPath != "" {
		return nil
	}
	f, err := elf.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if hasDebugSections(f) || f.Section(".symtab") != nil {
		return nil
	}
	issue := &debugIssue{Status: debugMissing, Image: path}
	if id, err := funkutil.BuildID(f); err == nil {
		issue.ImageID = id
	}
	return issue
}

func buildIDDebugPath(buildID string) string {
	return fmt.Sprintf("%s/.build-id/%s/%s.debug", globalDebugRoot, buildID[:2], buildID[2:])
}

// restoreLibraryBackups puts back the system libraries that a pre-0.8.4
// install unstripped in place, per safePath's backup sidecar.
//
// Nothing writes that sidecar any more — libraries are attached by address
// now (see funkutil.SymbolFileOffsets) and are never modified. This is purely
// so that uninstalling a shim installed by an older funkoverage still leaves
// the host as it found it. Drop it, along with internal/funkutil/libbackup.go,
// one release after 0.8.4.
func restoreLibraryBackups(safePath string) {
	backups := funkutil.ReadLibBackups(safePath)
	for lib, backupPath := range backups {
		if err := move(backupPath, lib); err != nil {
			fmt.Fprintf(os.Stderr, "warning: restore %s: %v\n", lib, err)
		}
	}
	_ = funkutil.WriteLibBackups(safePath, nil)
}

// resolveDebugFile returns the external debug file for binPath, or "".
// origPath is binPath's original absolute location (equal to binPath unless
// the binary has already been moved to SAFE_BIN_DIR) — .gnu_debuglink
// resolves relative to it. Tries, in order: .build-id, .gnu_debuglink (the
// standard GNU separate-debug convention), then .gnu_debugaltlink
// (dwz-compressed). A .gnu_debuglink file from a different build returns
// a *debugMismatchError instead, and no later step is tried.
func resolveDebugFile(binPath, origPath string) (string, error) {
	f, err := elf.Open(binPath)
	if err != nil {
		return "", fmt.Errorf("open elf: %w", err)
	}
	defer f.Close()

	if buildID, err := funkutil.BuildID(f); err == nil && len(buildID) > 2 {
		debugPath := buildIDDebugPath(buildID)
		if _, err := os.Stat(debugPath); err == nil {
			return debugPath, nil
		}
	}

	if linkPath := debugLinkPath(origPath, readGnuDebugLink(f)); linkPath != "" {
		if _, err := os.Stat(linkPath); err == nil {
			if err := checkDebugBuildID(binPath, f, linkPath); err != nil {
				return "", err
			}
			return linkPath, nil
		}
	}

	if altPath := readGnuDebugAltLink(f); altPath != "" {
		if debugPath := findDebugFile(altPath); debugPath != "" {
			return debugPath, nil
		}
	}

	return "", nil
}

// debugMismatchError: the debug file found by name is from another build of
// the image (typically an older -debuginfo package: openSUSE's debug names
// carry no version). Its symbols would point into code that isn't running.
type debugMismatchError struct {
	Image, Debug     string
	ImageID, DebugID string
}

func (e *debugMismatchError) Error() string {
	return fmt.Sprintf("debug file %s has build-id %s, %s has %s", e.Debug, e.DebugID, e.Image, e.ImageID)
}

// checkDebugBuildID returns a *debugMismatchError when debugPath and f both
// carry a GNU build-id and they differ. Unreadable files or a missing
// build-id on either side are not a mismatch: those keep the name-only trust.
func checkDebugBuildID(binPath string, f *elf.File, debugPath string) error {
	imageID, err := funkutil.BuildID(f)
	if err != nil {
		return nil
	}
	df, err := elf.Open(debugPath)
	if err != nil {
		return nil
	}
	defer df.Close()
	debugID, err := funkutil.BuildID(df)
	if err != nil || debugID == imageID {
		return nil
	}
	return &debugMismatchError{Image: binPath, Debug: debugPath, ImageID: imageID, DebugID: debugID}
}

// readGnuDebugAltLink extracts the alt file path from .gnu_debugaltlink section.
func readGnuDebugAltLink(f *elf.File) string {
	sec := f.Section(".gnu_debugaltlink")
	if sec == nil {
		return ""
	}
	data, err := sec.Data()
	if err != nil || len(data) == 0 {
		return ""
	}
	// .gnu_debugaltlink contains: null-terminated filename + build-id bytes
	if i := bytes.IndexByte(data, 0); i > 0 {
		return string(data[:i])
	}
	return ""
}

// readGnuDebugLink extracts the debug file basename from the standard
// .gnu_debuglink section (null-terminated name, then a padded CRC32 we
// don't need here).
func readGnuDebugLink(f *elf.File) string {
	sec := f.Section(".gnu_debuglink")
	if sec == nil {
		return ""
	}
	data, err := sec.Data()
	if err != nil || len(data) == 0 {
		return ""
	}
	if i := bytes.IndexByte(data, 0); i > 0 {
		return string(data[:i])
	}
	return ""
}

// debugLinkPath resolves the standard GNU debug-link convention used by
// rpm/dpkg debuginfo packages: <debugRoot>/<canonical-dir-of-binary>/<name>.
// The directory must be canonicalized (e.g. /lib64 -> /usr/lib64 on
// merged-/usr systems) since that's where debuginfo packages actually
// install their files.
func debugLinkPath(origPath, linkName string) string {
	if linkName == "" {
		return ""
	}
	dir := filepath.Dir(origPath)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return filepath.Join(globalDebugRoot, dir, linkName)
}

// findDebugFile locates a debug file given an alt-link path.
func findDebugFile(altPath string) string {
	// Try direct path
	if _, err := os.Stat(altPath); err == nil {
		return altPath
	}
	// Try relative to globalDebugRoot
	relPath := filepath.Join(globalDebugRoot, altPath)
	if _, err := os.Stat(relPath); err == nil {
		return relPath
	}
	// Try globalDebugRoot/.dwz/<basename>
	if base := filepath.Base(altPath); base != altPath {
		dwzPath := filepath.Join(globalDebugRoot, ".dwz", base)
		if _, err := os.Stat(dwzPath); err == nil {
			return dwzPath
		}
	}
	return ""
}

func move(source, destination string) error {
	err := os.Rename(source, destination)
	if errors.Is(err, syscall.EXDEV) {
		return moveCrossDevice(source, destination)
	}
	return err
}

// moveCrossDevice copies source to destination (mode, mtime, and, best-effort,
// ownership included — see copyFile) and removes source, for the rare case
// where SAFE_BIN_DIR and the original binary's directory are on different
// filesystems and os.Rename can't do it atomically.
func moveCrossDevice(source, destination string) error {
	fi, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if err := copyFile(source, destination, fi); err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	_ = os.Chtimes(destination, fi.ModTime(), fi.ModTime())
	return os.Remove(source)
}
