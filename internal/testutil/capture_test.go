package testutil

import (
	"os"
	"strings"
	"testing"
)

// TestCaptureOutputLarge pins that the pipe is drained while fn runs: 1 MiB
// is far past the 64 KiB pipe buffer, so a capture that only reads after fn
// returns hangs here instead of failing.
func TestCaptureOutputLarge(t *testing.T) {
	want := strings.Repeat("x", 1<<20)
	stdout := os.Stdout
	out := CaptureOutput(t, &os.Stdout, func() {
		if _, err := os.Stdout.WriteString(want); err != nil {
			t.Errorf("write to captured stdout: %v", err)
		}
	})
	if len(out) != 1<<20 {
		t.Errorf("captured %d bytes, want %d", len(out), 1<<20)
	}
	if out != want {
		t.Error("captured output differs from what was written")
	}
	if os.Stdout != stdout {
		t.Error("os.Stdout was not restored after CaptureOutput")
	}
}
