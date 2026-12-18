package funkutil

import (
	"fmt"
	"os"
	"testing"
	"time"

	"funkoverage/internal/testutil"
)

func TestLogStem(t *testing.T) {
	ts := time.Date(2026, 12, 18, 8, 41, 5, 123, time.UTC)
	want := fmt.Sprintf("/d/foo_20261218-084105_%d", ts.UnixNano())
	if got := LogStem("/d", "foo", ts); got != want {
		t.Errorf("LogStem = %q, want %q", got, want)
	}
}

func TestDemangle(t *testing.T) {
	for _, c := range []struct{ raw, want string }{
		{"_ZN3foo3barEv@GLIBC_2.2", "foo::bar()"},
		{"memcpy@GLIBC_2.14", "memcpy"},
	} {
		if got := Demangle(c.raw); got != c.want {
			t.Errorf("Demangle(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestDebugf(t *testing.T) {
	t.Setenv("FUNKOVERAGE_DEBUG", "")
	if out := testutil.CaptureOutput(t, &os.Stderr, func() { Debugf("silent %d", 1) }); out != "" {
		t.Errorf("Debugf without FUNKOVERAGE_DEBUG wrote %q, want nothing", out)
	}

	t.Setenv("FUNKOVERAGE_DEBUG", "1")
	want := "loud 42\n"
	if out := testutil.CaptureOutput(t, &os.Stderr, func() { Debugf("loud %d", 42) }); out != want {
		t.Errorf("Debugf with FUNKOVERAGE_DEBUG wrote %q, want %q", out, want)
	}
}
