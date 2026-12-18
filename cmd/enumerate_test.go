package main

import (
	"debug/elf"
	"errors"
	"maps"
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
		var issues []*debugIssue
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			funcs, _, issues, err = EnumerateFunctionsAt(rt, rt, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})

		if len(issues) != 1 {
			t.Fatalf("issues = %d, want 1", len(issues))
		}
		img := canonicalPath(rt)
		if issues[0].Status != debugMismatch {
			t.Errorf("status = %v, want debugMismatch", issues[0].Status)
		}
		if issues[0].Image != img {
			t.Errorf("issue image = %q, want %q", issues[0].Image, img)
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

		var issues []*debugIssue
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			_, _, issues, err = EnumerateFunctionsAt(rt, rt, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})
		if len(issues) != 0 || stderr != "" {
			t.Errorf("matching build-ids: issues = %d, stderr = %q; want none", len(issues), stderr)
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

// TestEnumerateFuncs_StrictBuildIDMismatch: a mismatch on the main image
// fails both --strict modes, before any functions log is written; without
// --strict the log carries the mismatch marker.
func TestEnumerateFuncs_StrictBuildIDMismatch(t *testing.T) {
	requireBuildTools(t)
	tmp := useDebugRoot(t)
	rt := compileWithBuildID(t, tmp, "runtime", runtimeLibSrc, "-shared", "-fPIC")
	other := compileWithBuildID(t, tmp, "other", otherLibSrc, "-shared", "-fPIC")
	installDebugInfo(t, rt, other)
	logDir := filepath.Join(tmp, "logs")

	for _, strict := range []strictMode{strictMain, strictAll} {
		testutil.CaptureOutput(t, &os.Stderr, func() {
			_, err := enumerateFuncs(rt, rt, "runtime", logDir, MainBinaryOnly, nil, strict)
			if err == nil {
				t.Fatalf("--strict=%s enumerateFuncs accepted a build-id mismatch", strict)
			}
			if want := "missing or mismatched debuginfo in 1 image(s) (--strict=" + strict.String() + ")"; !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want %q", err, want)
			}
		})
		if entries, _ := os.ReadDir(logDir); len(entries) != 0 {
			t.Errorf("--strict=%s failure left %d file(s) in log dir", strict, len(entries))
		}
	}

	testutil.CaptureOutput(t, &os.Stderr, func() {
		if _, err := enumerateFuncs(rt, rt, "runtime", logDir, MainBinaryOnly, nil, strictOff); err != nil {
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

// missingSrc has one exported and one filtered function: stripping it still
// leaves a symbol in .dynsym, so it reports exported-only coverage exactly like
// the bootctl/ssh-keygen case the issue describes.
const missingSrc = "int exported_func(void) { return 1; }\nint main(void) { return exported_func(); }\n"

func stripAll(t *testing.T, bin string) {
	t.Helper()
	if out, err := exec.Command("strip", "--strip-all", bin).CombinedOutput(); err != nil {
		t.Fatalf("strip --strip-all: %v\n%s", err, out)
	}
}

// TestEnumerateFunctionsAt_MainImageWithoutFunctions: a main image that yields
// nothing (e.g. only filtered symbols in .dynsym, as with gpg) used to vanish
// from the report silently because the libraries kept the total non-zero.
func TestEnumerateFunctionsAt_MainImageWithoutFunctions(t *testing.T) {
	requireBuildTools(t)
	tmp := useDebugRoot(t)

	libSrc := filepath.Join(tmp, "lib.c")
	if err := os.WriteFile(libSrc, []byte("int lib_func(void) { return 1; }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(tmp, "libwarn.so")
	if out, err := exec.Command("gcc", "-shared", "-fPIC", "-g", "-o", lib, libSrc).CombinedOutput(); err != nil {
		t.Fatalf("compile lib: %v\n%s", err, out)
	}
	mainSrc := filepath.Join(tmp, "main.c")
	if err := os.WriteFile(mainSrc, []byte("int lib_func(void);\nint main(void) { return lib_func(); }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tmp, "prog")
	// -nostartfiles leaves no crt startup stubs, so main (filtered) is the only
	// defined function and the main image enumerates to nothing while the
	// library keeps the total non-zero, as with gpg in the issue. -g keeps a
	// .debug_* section, so there is no debug issue to explain it.
	if out, err := exec.Command("gcc", "-g", "-nostartfiles", "-o", bin, mainSrc, lib, "-Wl,-rpath,"+tmp).CombinedOutput(); err != nil {
		t.Fatalf("compile main: %v\n%s", err, out)
	}

	var funcs map[string]funkutil.ImageFuncs
	stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
		var err error
		funcs, _, _, err = EnumerateFunctionsAt(bin, bin, WithLibraries, nil)
		if err != nil {
			t.Errorf("EnumerateFunctionsAt: %v", err)
		}
	})
	if want := "warning: " + bin + ": no functions found in the main image; it is not traced"; !strings.Contains(stderr, want) {
		t.Errorf("stderr %q missing %q", stderr, want)
	}
	if _, ok := funcs[canonicalPath(bin)]; ok {
		t.Error("main image with zero functions must not appear in the result")
	}
	if _, ok := funcs[canonicalPath(lib)]; !ok {
		t.Errorf("library missing from result, keys: %v", slices.Sorted(maps.Keys(funcs)))
	}

	// With a debug issue the stderr warning about it already explains the
	// missing functions, so the zero-function warning must not repeat it.
	t.Run("debug issue suppresses it", func(t *testing.T) {
		requireTool(t, "strip")
		tmp := useDebugRoot(t)
		bin := compileWithBuildID(t, tmp, "prog", missingSrc)
		stripAll(t, bin)

		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			_, _, issues, err := EnumerateFunctionsAt(bin, bin, WithLibraries, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
			if len(issues) != 1 || issues[0].Status != debugMissing {
				t.Errorf("issues = %+v, want one debugMissing for the stripped main image", issues)
			}
		})
		if strings.Contains(stderr, "no functions found in the main image") {
			t.Errorf("stderr %q repeats the zero-function warning next to a debug issue", stderr)
		}
	})
}

// TestEnumerateFunctionsAt_MissingDebugFile: a stripped binary with no debug
// file at all is enumerated from .dynsym only and must say so. Its lack of a
// .symtab is what separates it from an unstripped binary or one with a matching
// debug file, which lose nothing and stay silent.
func TestEnumerateFunctionsAt_MissingDebugFile(t *testing.T) {
	requireBuildTools(t)
	requireTool(t, "strip")

	t.Run("stripped binary", func(t *testing.T) {
		tmp := useDebugRoot(t)
		// -rdynamic puts exported_func in .dynsym, so stripping leaves it there.
		bin := compileWithBuildID(t, tmp, "prog", missingSrc, "-rdynamic")
		stripAll(t, bin)

		var funcs map[string]funkutil.ImageFuncs
		var issues []*debugIssue
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			funcs, _, issues, err = EnumerateFunctionsAt(bin, bin, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})
		img, id := canonicalPath(bin), buildIDOf(t, bin)
		if got := funcs[img].Len(); got == 0 {
			t.Fatal("fixture broken: the stripped binary must still yield .dynsym functions")
		}
		if len(issues) != 1 {
			t.Fatalf("issues = %d, want 1 (a stripped binary with no debug file)", len(issues))
		}
		if issues[0].Status != debugMissing || issues[0].Image != img || issues[0].ImageID != id {
			t.Errorf("issue = %+v, want debugMissing for %s build-id %s", issues[0], img, id)
		}
		for _, s := range []string{
			"warning: " + img + ": no debug file for build-id " + id,
			"debug-only functions are not traced (install the matching debuginfo)",
		} {
			if !strings.Contains(stderr, s) {
				t.Errorf("stderr %q missing %q", stderr, s)
			}
		}
	})

	t.Run("no build-id", func(t *testing.T) {
		// Same stripped-and-silent case, but nothing to name in the warning.
		tmp := useDebugRoot(t)
		src := filepath.Join(tmp, "nobtid.c")
		if err := os.WriteFile(src, []byte(missingSrc), 0644); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(tmp, "nobtid")
		if out, err := exec.Command("gcc", "-Wl,--build-id=none", "-rdynamic", "-o", bin, src).CombinedOutput(); err != nil {
			t.Fatalf("compile: %v\n%s", err, out)
		}
		stripAll(t, bin)

		var issues []*debugIssue
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			_, _, issues, err = EnumerateFunctionsAt(bin, bin, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})
		if len(issues) != 1 || issues[0].Status != debugMissing || issues[0].ImageID != "" {
			t.Fatalf("issues = %+v, want one debugMissing with no build-id", issues)
		}
		if want := "warning: " + canonicalPath(bin) + ": no debug file (no build-id); debug-only functions are not traced"; !strings.Contains(stderr, want) {
			t.Errorf("stderr %q missing %q", stderr, want)
		}
	})

	t.Run("unstripped .symtab", func(t *testing.T) {
		// Compiled without -g: no .debug_* section, but .symtab carries every
		// function, so nothing is missing.
		tmp := useDebugRoot(t)
		src := filepath.Join(tmp, "plain.c")
		if err := os.WriteFile(src, []byte(missingSrc), 0644); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(tmp, "plain")
		if out, err := exec.Command("gcc", "-Wl,--build-id", "-o", bin, src).CombinedOutput(); err != nil {
			t.Fatalf("compile: %v\n%s", err, out)
		}

		var issues []*debugIssue
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			_, _, issues, err = EnumerateFunctionsAt(bin, bin, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})
		if len(issues) != 0 || stderr != "" {
			t.Errorf("unstripped binary: issues = %d, stderr = %q; want none", len(issues), stderr)
		}
	})

	t.Run("matching debug file", func(t *testing.T) {
		tmp := useDebugRoot(t)
		bin := compileWithBuildID(t, tmp, "prog", missingSrc)
		installDebugInfo(t, bin, bin)

		var issues []*debugIssue
		stderr := testutil.CaptureOutput(t, &os.Stderr, func() {
			var err error
			_, _, issues, err = EnumerateFunctionsAt(bin, bin, MainBinaryOnly, nil)
			if err != nil {
				t.Errorf("EnumerateFunctionsAt: %v", err)
			}
		})
		if len(issues) != 0 || stderr != "" {
			t.Errorf("matching debug file: issues = %d, stderr = %q; want none", len(issues), stderr)
		}
	})
}

// TestEnumerateFuncs_StrictMissingDebugFile: a missing debug file on the main
// image fails both --strict modes, exactly like on a mismatch, before any
// functions log is written; without --strict the log carries the missing marker.
func TestEnumerateFuncs_StrictMissingDebugFile(t *testing.T) {
	requireBuildTools(t)
	requireTool(t, "strip")
	tmp := useDebugRoot(t)
	bin := compileWithBuildID(t, tmp, "prog", missingSrc, "-rdynamic")
	stripAll(t, bin)
	logDir := filepath.Join(tmp, "logs")

	for _, strict := range []strictMode{strictMain, strictAll} {
		testutil.CaptureOutput(t, &os.Stderr, func() {
			_, err := enumerateFuncs(bin, bin, "prog", logDir, MainBinaryOnly, nil, strict)
			if err == nil {
				t.Fatalf("--strict=%s enumerateFuncs accepted a missing debug file", strict)
			}
			if want := "missing or mismatched debuginfo in 1 image(s) (--strict=" + strict.String() + ")"; !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want %q", err, want)
			}
		})
		if entries, err := os.ReadDir(logDir); err == nil && len(entries) != 0 {
			t.Errorf("--strict=%s failure left %d file(s) in log dir", strict, len(entries))
		}
	}

	testutil.CaptureOutput(t, &os.Stderr, func() {
		if _, err := enumerateFuncs(bin, bin, "prog", logDir, MainBinaryOnly, nil, strictOff); err != nil {
			t.Errorf("non-strict enumerateFuncs: %v", err)
		}
	})
	logs, _ := filepath.Glob(filepath.Join(logDir, "prog_*_functions.log"))
	if len(logs) != 1 {
		t.Fatalf("functions logs = %v, want exactly one", logs)
	}
	content, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if want := "DEBUGINFO_MISSING " + canonicalPath(bin) + "\n"; !strings.Contains(string(content), want) {
		t.Errorf("functions log missing %q:\n%s", want, content)
	}
}

// TestEnumerateFuncs_StrictLibraryMissingDebugFile: a stripped library without
// its -debuginfo warns and marks the functions log like the main image, but
// only --strict=all fails on it. --strict=main (bare --strict) installs, and
// the log keeps the DEBUGINFO_MISSING line.
func TestEnumerateFuncs_StrictLibraryMissingDebugFile(t *testing.T) {
	requireBuildTools(t)
	requireTool(t, "strip")
	tmp := useDebugRoot(t)

	libSrc := filepath.Join(tmp, "lib.c")
	if err := os.WriteFile(libSrc, []byte("int lib_func(void) { return 1; }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(tmp, "libstripped.so")
	if out, err := exec.Command("gcc", "-shared", "-fPIC", "-g", "-Wl,--build-id", "-o", lib, libSrc).CombinedOutput(); err != nil {
		t.Fatalf("compile lib: %v\n%s", err, out)
	}
	stripAll(t, lib) // .dynsym keeps lib_func; .symtab and .debug_* are gone
	mainSrc := "int lib_func(void);\nint main(void) { return lib_func(); }\n"
	bin := compileWithBuildID(t, tmp, "prog", mainSrc, lib, "-Wl,-rpath,"+tmp)

	var issues []*debugIssue
	testutil.CaptureOutput(t, &os.Stderr, func() {
		var err error
		_, _, issues, err = EnumerateFunctionsAt(bin, bin, WithLibraries, nil)
		if err != nil {
			t.Errorf("EnumerateFunctionsAt: %v", err)
		}
	})
	img := canonicalPath(lib)
	if len(issues) != 1 || issues[0].Status != debugMissing || issues[0].Image != img {
		t.Fatalf("issues = %+v, want one debugMissing for %s", issues, img)
	}
	if !issues[0].Lib {
		t.Error("library issue not marked Lib: --strict=main would count it as the main image")
	}

	logDir := filepath.Join(tmp, "logs")
	testutil.CaptureOutput(t, &os.Stderr, func() {
		if _, err := enumerateFuncs(bin, bin, "prog", logDir, WithLibraries, nil, strictMain); err != nil {
			t.Errorf("--strict=main enumerateFuncs: %v", err)
		}
	})
	logs, _ := filepath.Glob(filepath.Join(logDir, "prog_*_functions.log"))
	if len(logs) != 1 {
		t.Fatalf("--strict=main functions logs = %v, want exactly one", logs)
	}
	content, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if want := "DEBUGINFO_MISSING " + img + "\n"; !strings.Contains(string(content), want) {
		t.Errorf("functions log missing %q:\n%s", want, content)
	}

	logDir = filepath.Join(tmp, "logs-all")
	testutil.CaptureOutput(t, &os.Stderr, func() {
		_, err := enumerateFuncs(bin, bin, "prog", logDir, WithLibraries, nil, strictAll)
		if err == nil {
			t.Fatal("--strict=all enumerateFuncs accepted a library without debuginfo")
		}
		if want := "missing or mismatched debuginfo in 1 image(s) (--strict=all)"; !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	})
	if entries, err := os.ReadDir(logDir); err == nil && len(entries) != 0 {
		t.Errorf("--strict=all failure left %d file(s) in log dir", len(entries))
	}
}
