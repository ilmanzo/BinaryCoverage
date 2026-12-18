// Package testutil holds small test-only helpers shared between the
// funkoverage CLI and funkoverage-shim test suites (both package main, so
// they can't import each other's test helpers directly).
package testutil

import (
	"io"
	"os"
	"sync"
	"testing"
)

// CaptureOutput redirects *stream to a pipe for the duration of fn and
// returns everything written to it. Pass &os.Stdout or &os.Stderr.
//
// The read end is drained while fn runs: fn writing more than the pipe
// buffer (64 KiB) would otherwise block forever. *stream is restored and the
// pipe closed by defer, so fn calling runtime.Goexit (t.Fatal, t.FailNow)
// still puts the real stream back.
func CaptureOutput(t *testing.T, stream **os.File, fn func()) string {
	t.Helper()
	old := *stream
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	outc := make(chan []byte, 1)
	go func() {
		defer r.Close()
		out, _ := io.ReadAll(r)
		outc <- out
	}()

	closeW := sync.OnceFunc(func() { w.Close() })
	defer func() {
		*stream = old
		closeW()
	}()

	*stream = w
	fn()
	closeW()
	return string(<-outc)
}
