package main

import (
	"debug/elf"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"funkoverage/internal/funkutil"
	"funkoverage/internal/testutil"
)

// compileWithBuildID builds src into dir/name with a GNU build-id. Distinct
// sources give distinct build-ids, which is what the mismatch tests rely on.
func compileWithBuildID(t *testing.T, dir, name, src string, extra ...string) string {
	t.Helper()
	srcPath := filepath.Join(dir, name+".c")
	if err := os.WriteFile(srcPath, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name)
	args := append([]string{"-g", "-Wl,--build-id", "-o", out, srcPath}, extra...)
	if o, err := exec.Command("gcc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile %s: %v\n%s", name, err, o)
	}
	return out
}

// installDebugInfo does what a -debuginfo package does for bin: debugSrc's
// debug symbols are placed under globalDebugRoot at bin's location, and bin is
// stripped and pointed at them with .gnu_debuglink. debugSrc == bin is the
// matching package.
func installDebugInfo(t *testing.T, bin, debugSrc string) string {
	t.Helper()
	realDir, err := filepath.EvalSymlinks(filepath.Dir(bin))
	if err != nil {
		t.Fatal(err)
	}
	debugDir := filepath.Join(globalDebugRoot, realDir)
	if err := os.MkdirAll(debugDir, 0755); err != nil {
		t.Fatal(err)
	}
	debugFile := filepath.Join(debugDir, filepath.Base(bin)+".debug")
	if out, err := exec.Command("objcopy", "--only-keep-debug", debugSrc, debugFile).CombinedOutput(); err != nil {
		t.Fatalf("objcopy --only-keep-debug: %v\n%s", err, out)
	}
	if out, err := exec.Command("objcopy", "--strip-debug", "--add-gnu-debuglink="+debugFile, bin).CombinedOutput(); err != nil {
		t.Fatalf("objcopy --add-gnu-debuglink: %v\n%s", err, out)
	}
	return debugFile
}

func buildIDOf(t *testing.T, path string) string {
	t.Helper()
	f, err := elf.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	id, err := funkutil.BuildID(f)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func requireBuildTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"gcc", "objcopy"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
}

// useDebugRoot points globalDebugRoot at a fresh directory for the test.
func useDebugRoot(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	orig := globalDebugRoot
	globalDebugRoot = filepath.Join(tmp, "debugroot")
	t.Cleanup(func() { globalDebugRoot = orig })
	return tmp
}

func TestResolveDebugFile_BuildIDMismatch(t *testing.T) {
	requireBuildTools(t)

	t.Run("mismatch", func(t *testing.T) {
		tmp := useDebugRoot(t)
		bin := compileWithBuildID(t, tmp, "prog", "int main(void) { return 0; }\n")
		other := compileWithBuildID(t, tmp, "other", "int main(void) { return 1; }\n")
		debugFile := installDebugInfo(t, bin, other)

		got, err := resolveDebugFile(bin, bin)
		var mm *debugMismatchError
		if !errors.As(err, &mm) {
			t.Fatalf("resolveDebugFile err = %v, want *debugMismatchError", err)
		}
		if got != "" {
			t.Errorf("resolveDebugFile path = %q, want none for a mismatched debug file", got)
		}
		if mm.Debug != debugFile || mm.DebugID != buildIDOf(t, other) || mm.ImageID != buildIDOf(t, bin) {
			t.Errorf("mismatch = %+v, want debug %s, debug id %s, image id %s", mm, debugFile, buildIDOf(t, other), buildIDOf(t, bin))
		}
	})

	t.Run("match", func(t *testing.T) {
		tmp := useDebugRoot(t)
		bin := compileWithBuildID(t, tmp, "prog", "int main(void) { return 0; }\n")
		debugFile := installDebugInfo(t, bin, bin)

		got, err := resolveDebugFile(bin, bin)
		if err != nil {
			t.Fatalf("resolveDebugFile: %v", err)
		}
		if got != debugFile {
			t.Errorf("resolveDebugFile = %q, want %q", got, debugFile)
		}
	})
}

// A dwz-style .gnu_debugaltlink file has a different build-id by design. It
// must never be reported as a mismatch.
func TestResolveDebugFile_AltLinkBuildIDDiffers(t *testing.T) {
	requireBuildTools(t)
	tmp := useDebugRoot(t)
	bin := compileWithBuildID(t, tmp, "prog", "int main(void) { return 0; }\n")
	alt := compileWithBuildID(t, tmp, "alt", "int alt_marker(void) { return 1; }\n", "-shared", "-fPIC")
	if buildIDOf(t, alt) == buildIDOf(t, bin) {
		t.Fatal("test setup: alt file must have a distinct build-id")
	}
	// dwz writes an absolute altlink path; findDebugFile resolves it directly.
	dwzDir := filepath.Join(globalDebugRoot, ".dwz")
	if err := os.MkdirAll(dwzDir, 0755); err != nil {
		t.Fatal(err)
	}
	altFile := filepath.Join(dwzDir, "prog-alt.debug")
	if err := os.Rename(alt, altFile); err != nil {
		t.Fatal(err)
	}
	blob := filepath.Join(tmp, "altlink.bin")
	if err := os.WriteFile(blob, []byte(altFile+"\x00"), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("objcopy", "--add-section", ".gnu_debugaltlink="+blob, bin).CombinedOutput(); err != nil {
		t.Fatalf("objcopy --add-section: %v\n%s", err, out)
	}

	got, err := resolveDebugFile(bin, bin)
	if err != nil {
		t.Fatalf("resolveDebugFile err = %v, want nil: an altlink build-id is not a mismatch", err)
	}
	if got != altFile {
		t.Errorf("resolveDebugFile = %q, want %q", got, altFile)
	}
}

const (
	runtimeLibSrc = "int public_func(void) { return 1; }\n"
	otherLibSrc   = "int public_func(void) { return 2; }\nint other_func(void) { return 3; }\n"
)

func TestEnumerateFunctionsAt_BuildIDMismatch(t *testing.T) {
	requireBuildTools(t)

	t.Run("mismatch", func(t *testing.T) {
		tmp := useDebugRoot(t)
		rt := compileWithBuildID(t, tmp, "runtime", runtimeLibSrc, "-shared", "-fPIC")
		other := compileWithBuildID(t, tmp, "other", otherLibSrc, "-shared", "-fPIC")
		installDebugInfo(t, rt, other)

		var funcs map[string]funkutil.ImageFuncs
		var mismatches []*debugMismatchError
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			funcs, _, mismatches, err = EnumerateFunctionsAt(rt, rt, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})

		if len(mismatches) != 1 {
			t.Fatalf("mismatches = %d, want 1", len(mismatches))
		}
		img := canonicalPath(rt)
		if mismatches[0].Image != img {
			t.Errorf("mismatch image = %q, want %q", mismatches[0].Image, img)
		}
		names := funcs[img].Names
		if !slices.Contains(names, "public_func") || slices.Contains(names, "other_func") {
			t.Errorf("functions = %v, want public_func only (other_func lives only in the mismatched debug file)", names)
		}
		for _, s := range []string{"warning: " + img + ": debug file", "has build-id " + buildIDOf(t, other), "binary has " + buildIDOf(t, rt), "ignored, debug-only functions are not traced"} {
			if !strings.Contains(stderr, s) {
				t.Errorf("stderr %q missing %q", stderr, s)
			}
		}
	})

	t.Run("match", func(t *testing.T) {
		tmp := useDebugRoot(t)
		rt := compileWithBuildID(t, tmp, "runtime", runtimeLibSrc, "-shared", "-fPIC")
		installDebugInfo(t, rt, rt)

		var mismatches []*debugMismatchError
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			_, _, mismatches, err = EnumerateFunctionsAt(rt, rt, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})
		if len(mismatches) != 0 || stderr != "" {
			t.Errorf("matching build-ids: mismatches = %d, stderr = %q; want none", len(mismatches), stderr)
		}
	})
}

// TestHasDebugInfo_MismatchCounts: install must not refuse a binary whose
// debuginfo is installed but from another build; it warns, or fails --strict.
func TestHasDebugInfo_MismatchCounts(t *testing.T) {
	requireBuildTools(t)
	tmp := useDebugRoot(t)
	bin := compileWithBuildID(t, tmp, "prog", "int main(void) { return 0; }\n")
	other := compileWithBuildID(t, tmp, "other", "int main(void) { return 1; }\n")
	installDebugInfo(t, bin, other)

	got, err := hasDebugInfo(bin)
	if err != nil || !got {
		t.Errorf("hasDebugInfo = %v, %v; want true, nil", got, err)
	}
}

// TestEnumerateFuncs_StrictBuildIDMismatch: --strict must fail before any
// functions log is written; without it the log carries the mismatch marker.
func TestEnumerateFuncs_StrictBuildIDMismatch(t *testing.T) {
	requireBuildTools(t)
	tmp := useDebugRoot(t)
	rt := compileWithBuildID(t, tmp, "runtime", runtimeLibSrc, "-shared", "-fPIC")
	other := compileWithBuildID(t, tmp, "other", otherLibSrc, "-shared", "-fPIC")
	installDebugInfo(t, rt, other)
	logDir := filepath.Join(tmp, "logs")

	testutil.CaptureOutput(t, &os.Stderr, func() {
		if _, err := enumerateFuncs(rt, rt, "runtime", logDir, MainBinaryOnly, nil, true); err == nil {
			t.Error("strict enumerateFuncs accepted a build-id mismatch")
		}
	})
	if entries, _ := os.ReadDir(logDir); len(entries) != 0 {
		t.Errorf("strict failure left %d file(s) in log dir", len(entries))
	}

	testutil.CaptureOutput(t, &os.Stderr, func() {
		if _, err := enumerateFuncs(rt, rt, "runtime", logDir, MainBinaryOnly, nil, false); err != nil {
			t.Errorf("non-strict enumerateFuncs: %v", err)
		}
	})
	logs, _ := filepath.Glob(filepath.Join(logDir, "runtime_*_functions.log"))
	if len(logs) != 1 {
		t.Fatalf("functions logs = %v, want exactly one", logs)
	}
	content, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if want := "DEBUGINFO_MISMATCH " + canonicalPath(rt) + "\n"; !strings.Contains(string(content), want) {
		t.Errorf("functions log missing %q:\n%s", want, content)
	}
}
