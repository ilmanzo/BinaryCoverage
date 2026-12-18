package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildGoBinary compiles pkg into tmp and returns the resulting path.
func buildGoBinary(t *testing.T, tmp, pkg string) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not found")
	}
	out := filepath.Join(tmp, filepath.Base(pkg))
	if buildOut, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, buildOut)
	}
	return out
}

// TestValidateInstallTarget_RefusesShim verifies that installing over an
// existing shim is refused: re-shimming a shim would nest tracers and
// relocate the shim itself into SAFE_BIN_DIR as if it were the original.
func TestValidateInstallTarget_RefusesShim(t *testing.T) {
	shim := buildGoBinary(t, t.TempDir(), shimMainPackage)

	_, err := validateInstallTarget(shim, t.TempDir(), WithLibraries)
	if err == nil {
		t.Fatal("validateInstallTarget accepted a funkoverage-shim")
	}
	if !strings.Contains(err.Error(), "funkoverage-shim") {
		t.Errorf("error = %q, want it to mention funkoverage-shim", err)
	}
}

// TestValidateInstallTarget_AllowsOtherGoBinary guards against the check
// rejecting every Go binary: only the shim's own main package may be refused.
func TestValidateInstallTarget_AllowsOtherGoBinary(t *testing.T) {
	cli := buildGoBinary(t, t.TempDir(), "funkoverage/cmd")

	_, err := validateInstallTarget(cli, t.TempDir(), WithLibraries)
	if err != nil && strings.Contains(err.Error(), "is a funkoverage-shim") {
		t.Errorf("validateInstallTarget refused a non-shim Go binary: %v", err)
	}
}
