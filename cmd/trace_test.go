package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"funkoverage/internal/funkutil"
)

// A terminal-generated INT/QUIT/HUP already reached the child's process group;
// anything else (no tty, kill -TERM <pid>) reaches only us and must be relayed.
func TestForwardSignal(t *testing.T) {
	tests := []struct {
		sig  syscall.Signal
		tty  bool
		want bool
	}{
		{syscall.SIGINT, false, true},
		{syscall.SIGQUIT, false, true},
		{syscall.SIGHUP, false, true},
		{syscall.SIGTERM, false, true},
		{syscall.SIGINT, true, false},
		{syscall.SIGQUIT, true, false},
		{syscall.SIGHUP, true, false},
		{syscall.SIGTERM, true, true},
	}
	for _, tt := range tests {
		if got := forwardSignal(tt.sig, tt.tty); got != tt.want {
			t.Errorf("forwardSignal(%v, ttyForeground=%t) = %t, want %t", tt.sig, tt.tty, got, tt.want)
		}
	}
}

// traceInline used to die on the first Ctrl-C, leaving the scratch symlink and
// sidecars behind so a later install failed with "already has a shim installed".
func TestTraceInline_CleansUpOnSignal(t *testing.T) {
	tests := []struct {
		name string
		shim string
		want int
	}{
		// go test's stdin is not a tty, so a bare INT to the CLI reaches nobody
		// else and must be forwarded for trace to be stoppable.
		{"SIGINT", "#!/bin/sh\ntrap 'kill $!; exit 5' INT\nkill -INT $PPID\nsleep 5 & wait\n", 5},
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
