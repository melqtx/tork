//go:build !windows

package session

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const Supported = true

// ReadyFDEnv names the environment variable carrying an inherited readiness
// pipe write FD from StartReady to the child worker.
const ReadyFDEnv = "TORK_READY_FD"

const maxWorkerLogBytes = 1 << 20 // 1 MiB

var ErrRunning = errors.New("background session is already running")

func runtimeDir(dir string) (string, error) {
	path := filepath.Join(dir, "session")
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("session path must be a real directory")
	}
	if err := os.Chmod(path, 0700); err != nil {
		return "", err
	}
	return path, nil
}

// Listen holds an OS lock for the lifetime of the worker. Only its owner can
// replace a stale socket; parallel launches cannot create competing engines.
func Listen(dir string) (net.Listener, func(), error) {
	run, err := runtimeDir(dir)
	if err != nil {
		return nil, nil, err
	}
	fd, err := syscall.Open(filepath.Join(run, "owner.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, nil, err
	}
	lock := os.NewFile(uintptr(fd), "session owner")
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil, ErrRunning
		}
		return nil, nil, err
	}
	path := filepath.Join(run, "ui.sock")
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			lock.Close()
			return nil, nil, errors.New("session socket path is occupied by a regular file")
		}
		if err := os.Remove(path); err != nil {
			lock.Close()
			return nil, nil, err
		}
	} else if !os.IsNotExist(err) {
		lock.Close()
		return nil, nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("listen for UI: %w", err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		os.Remove(path)
		lock.Close()
		return nil, nil, err
	}
	return ln, func() { ln.Close(); os.Remove(path); lock.Close() }, nil
}

func dial(dir string) (net.Conn, error) {
	return net.DialTimeout("unix", filepath.Join(dir, "session", "ui.sock"), connectTimeout)
}

func openWorkerLog(run string) (*os.File, error) {
	logPath := filepath.Join(run, "worker.log")
	if fi, err := os.Lstat(logPath); err == nil && fi.Mode().IsRegular() && fi.Size() > maxWorkerLogBytes {
		_ = os.Rename(logPath, logPath+".1")
	}
	fd, err := syscall.Open(logPath, syscall.O_CREAT|syscall.O_APPEND|syscall.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "background log"), nil
}

// SignalReady notifies a parent waiting on TORK_READY_FD that the session
// listener is ready. It is safe to call repeatedly and is a no-op when unset.
func SignalReady() {
	raw := os.Getenv(ReadyFDEnv)
	if raw == "" {
		return
	}
	_ = os.Unsetenv(ReadyFDEnv)
	fd, err := strconv.Atoi(raw)
	if err != nil || fd <= 2 {
		return
	}
	f := os.NewFile(uintptr(fd), "session-ready")
	if f == nil {
		return
	}
	_, _ = f.Write([]byte{'1'})
	_ = f.Close()
}

func Start(executable, dir string, args []string) error {
	run, err := runtimeDir(dir)
	if err != nil {
		return err
	}
	log, err := openWorkerLog(run)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// StartReady launches the background worker with a readiness pipe (TORK_READY_FD)
// and waits until the worker signals readiness via SignalReady() (called by
// Serve), exits early, or timeout elapses.
func StartReady(executable, dir string, args []string, timeout time.Duration) error {
	run, err := runtimeDir(dir)
	if err != nil {
		return err
	}
	log, err := openWorkerLog(run)
	if err != nil {
		return err
	}
	defer log.Close()

	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()

	cmd := exec.Command(executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	cmd.ExtraFiles = []*os.File{w}
	env := os.Environ()
	filtered := make([]string, 0, len(env)+1)
	prefix := ReadyFDEnv + "="
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			filtered = append(filtered, kv)
		}
	}
	cmd.Env = append(filtered, prefix+"3")

	if err := cmd.Start(); err != nil {
		w.Close()
		return err
	}
	w.Close()
	go func() { _ = cmd.Wait() }()

	if timeout > 0 {
		_ = r.SetReadDeadline(time.Now().Add(timeout))
	}
	var buf [1]byte
	n, err := r.Read(buf[:])
	if n == 1 {
		return nil
	}
	if errors.Is(err, io.EOF) {
		return errors.New("background session exited before signaling readiness")
	}
	return err
}
