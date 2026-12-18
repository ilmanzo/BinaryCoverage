package main

import (
	"os"
	"path/filepath"
	"testing"

	"funkoverage/internal/funkutil"
)

// traceInline used to die on the first Ctrl-C, leaving the scratch symlink and
// sidecars behind so a later install failed with "already has a shim installed".
func TestTraceInline_CleansUpOnSignal(t *testing.T) {
	tests := []struct {
		name string
		shim string
		want int
	}{
		// The terminal sends INT to the whole process group; the CLI must not
		// deliver it a second time, so the child's own exit status survives.
		{"SIGINT", "#!/bin/sh\nkill -INT $PPID\nsleep 0.3\nexit 7\n", 7},
		// TERM reaches only the CLI, which forwards it to the child.
		{"SIGTERM", "#!/bin/sh\ntrap 'kill $!; exit 9' TERM\nkill -TERM $PPID\nsleep 5 & wait\n", 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			safeDir := filepath.Join(tmp, "safe")
			t.Setenv("SAFE_BIN_DIR", safeDir)
			t.Setenv("LOG_DIR", filepath.Join(tmp, "logs"))
			shim := filepath.Join(tmp, "shim.sh")
			if err := os.WriteFile(shim, []byte(tt.shim), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FUNKOVERAGE_SHIM", shim)

			bin := makeDummyShim(t, tmp)
			code, err := traceInline(bin, nil, WithLibraries, nil)
			if err != nil {
				t.Fatalf("traceInline: %v", err)
			}
			if code != tt.want {
				t.Errorf("exit code = %d, want %d", code, tt.want)
			}

			safePath := filepath.Join(safeDir, filepath.Base(bin))
			if _, err := os.Lstat(safePath); !os.IsNotExist(err) {
				t.Errorf("scratch entry %s left behind (err=%v)", safePath, err)
			}
			if got := funkutil.ReadFuncList(safePath); len(got) != 0 {
				t.Errorf("funcs sidecar left behind: %v", got)
			}
		})
	}
}
