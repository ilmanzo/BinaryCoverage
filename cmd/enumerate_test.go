package main

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"funkoverage/internal/funkutil"
	"funkoverage/internal/testutil"
)

// buildSharedLib links a shared library with a GNU build-id derived from its
// source, so two distinct sources yield two distinct build-ids.
func buildSharedLib(t *testing.T, dir, name, src string) string {
	t.Helper()
	srcPath := filepath.Join(dir, name+".c")
	if err := os.WriteFile(srcPath, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(dir, name+".so")
	if out, err := exec.Command("gcc", "-shared", "-fPIC", "-Wl,--build-id", "-o", lib, srcPath).CombinedOutput(); err != nil {
		t.Fatalf("compile %s: %v\n%s", name, err, out)
	}
	return lib
}

// splitDebug writes lib's debug symbols to a companion file, as distro
// -debuginfo packages do.
func splitDebug(t *testing.T, lib string) string {
	t.Helper()
	debug := lib + ".debug"
	if out, err := exec.Command("objcopy", "--only-keep-debug", lib, debug).CombinedOutput(); err != nil {
		t.Fatalf("objcopy --only-keep-debug: %v\n%s", err, out)
	}
	return debug
}

func TestDebugFuncAddrs_WarnsOnBuildIDMismatch(t *testing.T) {
	for _, tool := range []string{"gcc", "objcopy"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	dir := t.TempDir()
	rtPath := buildSharedLib(t, dir, "runtime", "int public_func(void) { return 1; }\n")
	otherPath := buildSharedLib(t, dir, "other", "int public_func(void) { return 2; }\nint other_func(void) { return 3; }\n")
	mismatchedDebug := splitDebug(t, otherPath)
	matchingDebug := splitDebug(t, rtPath)

	rf, err := elf.Open(rtPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	rtID, err := funkutil.BuildID(rf)
	if err != nil {
		t.Fatal(err)
	}
	mdf, err := elf.Open(mismatchedDebug)
	if err != nil {
		t.Fatal(err)
	}
	defer mdf.Close()
	dbgID, err := funkutil.BuildID(mdf)
	if err != nil {
		t.Fatal(err)
	}
	want := []funkutil.Func{{Raw: "public_func", Demangled: "public_func"}}

	out := testutil.CaptureOutput(t, &os.Stderr, func() {
		if addrs, _ := debugFuncAddrs(rtPath, rf, mismatchedDebug, want); len(addrs) != 0 {
			t.Errorf("mismatched debug file kept %d functions; want none", len(addrs))
		}
	})
	for _, s := range []string{"build-id", dbgID, rtID, "1 debug-only functions dropped"} {
		if !strings.Contains(out, s) {
			t.Errorf("stderr %q missing %q", out, s)
		}
	}

	out = testutil.CaptureOutput(t, &os.Stderr, func() {
		if addrs, _ := debugFuncAddrs(rtPath, rf, matchingDebug, want); len(addrs) != 1 {
			t.Errorf("matching debug file kept %d functions; want 1", len(addrs))
		}
	})
	if out != "" {
		t.Errorf("matching build-ids wrote to stderr: %q", out)
	}
}
