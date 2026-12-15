//go:build !windows

package session

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWorkerLogRotationAndReadinessPipe(t *testing.T) {
	dir := t.TempDir()
	run, err := runtimeDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(run, "worker.log")
	oversized := bytes.Repeat([]byte("a"), maxWorkerLogBytes+128)
	if err := os.WriteFile(logPath, oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openWorkerLog(run)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	rotated, err := os.Stat(logPath + ".1")
	if err != nil || rotated.Size() != int64(len(oversized)) {
		t.Fatalf("expected worker.log to rotate to worker.log.1: %v", err)
	}
	fresh, err := os.Stat(logPath)
	if err != nil || fresh.Size() != 0 {
		t.Fatalf("expected fresh empty worker.log after rotation, size=%d err=%v", fresh.Size(), err)
	}

	// Readiness pipe: SignalReady writes 1 byte and unsets TORK_READY_FD.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	dupFD, err := syscall.Dup(int(w.Fd()))
	if err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()
	t.Setenv(ReadyFDEnv, fmt.Sprintf("%d", dupFD))
	SignalReady()
	var b [1]byte
	if n, err := r.Read(b[:]); err != nil || n != 1 || b[0] != '1' {
		t.Fatalf("SignalReady pipe read = %d, %q, %v", n, b[:n], err)
	}
	if got := os.Getenv(ReadyFDEnv); got != "" {
		t.Fatalf("expected %s to be unset after SignalReady, got %q", ReadyFDEnv, got)
	}
}
