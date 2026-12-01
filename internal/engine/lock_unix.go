//go:build unix

package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type engineLock struct {
	f *os.File
}

// acquireEngineLock takes a non-blocking advisory flock on dir/.engine.lock so
// fresh installs skip opening legacy BoltDB while still preventing two
// concurrent foreground processes from corrupting the same downloads.
func acquireEngineLock(dir string) (*engineLock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, ".engine.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("piece database is locked - another tork owns the transfers "+
				"(check `tork status`; use `tork stop` before foreground/autopilot runs, or close the older foreground instance). lock: %s", lockPath)
		}
		return nil, err
	}
	return &engineLock{f: f}, nil
}

func (l *engineLock) Close() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}
