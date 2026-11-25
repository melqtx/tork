package filemove

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// skipOSTrashInTests can be enabled by test binaries (via SetSkipOSTrashForTests)
// so automated test runs never pollute the developer's real OS Trash, without
// importing Go's "testing" package into production binaries.
var skipOSTrashInTests bool

// SetSkipOSTrashForTests disables moving files to the real OS Trash during tests.
func SetSkipOSTrashForTests(skip bool) { skipOSTrashInTests = skip }

// MoveToTrash moves path to the OS Trash / Recycle Bin instead of permanently
// unlinking it. If path does not exist, it returns nil. On cross-device moves
// or unsupported setups where Trash is unavailable, it falls back to RemoveAll
// and reports trashed=false.
func MoveToTrash(path string) (trashed bool, err error) {
	if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	}
	if skipOSTrashInTests {
		return false, os.RemoveAll(path)
	}
	return moveToTrashPlatform(path, "")
}

// moveToTrashPlatform implements OS Trash moves. customTrashDir is used by
// unit tests to verify Trash placement without touching the user's real Trash.
func moveToTrashPlatform(path, customTrashDir string) (bool, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(absPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	switch runtime.GOOS {
	case "darwin":
		trashDir := customTrashDir
		if trashDir == "" {
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				return false, os.RemoveAll(absPath)
			}
			trashDir = filepath.Join(home, ".Trash")
		}
		if err := os.MkdirAll(trashDir, 0o700); err != nil {
			return false, os.RemoveAll(absPath)
		}
		dest := uniqueTrashTarget(trashDir, filepath.Base(absPath))
		if err := os.Rename(absPath, dest); err == nil {
			return true, nil
		}
		// Cross-volume or permission issue: fall back to direct removal.
		return false, os.RemoveAll(absPath)

	case "windows":
		if customTrashDir != "" {
			if err := os.MkdirAll(customTrashDir, 0o700); err == nil {
				dest := uniqueTrashTarget(customTrashDir, filepath.Base(absPath))
				if err := os.Rename(absPath, dest); err == nil {
					return true, nil
				}
			}
			return false, os.RemoveAll(absPath)
		}
		if err := moveToWindowsRecycleBin(absPath); err == nil {
			return true, nil
		}
		return false, os.RemoveAll(absPath)

	default:
		// FreeDesktop / XDG Trash specification (Linux, BSD, etc.).
		trashRoot := customTrashDir
		if trashRoot == "" {
			dataHome := os.Getenv("XDG_DATA_HOME")
			if dataHome == "" {
				home, err := os.UserHomeDir()
				if err != nil || home == "" {
					return false, os.RemoveAll(absPath)
				}
				dataHome = filepath.Join(home, ".local", "share")
			}
			trashRoot = filepath.Join(dataHome, "Trash")
		}
		filesDir := filepath.Join(trashRoot, "files")
		infoDir := filepath.Join(trashRoot, "info")
		if err := os.MkdirAll(filesDir, 0o700); err != nil {
			return false, os.RemoveAll(absPath)
		}
		if err := os.MkdirAll(infoDir, 0o700); err != nil {
			return false, os.RemoveAll(absPath)
		}
		base := filepath.Base(absPath)
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		infoBody := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
			encodeTrashPath(absPath),
			time.Now().Format("2006-01-02T15:04:05"),
		)
		// Atomically reserve the .trashinfo filename via O_EXCL per XDG Trash spec.
		for i := 1; i < 10000; i++ {
			name := base
			if i > 1 {
				name = fmt.Sprintf("%s-%d%s", stem, i, ext)
			}
			dest := filepath.Join(filesDir, name)
			if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
				continue
			}
			infoPath := filepath.Join(infoDir, name+".trashinfo")
			f, err := os.OpenFile(infoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			if err != nil {
				return false, os.RemoveAll(absPath)
			}
			_, writeErr := f.WriteString(infoBody)
			closeErr := f.Close()
			if writeErr != nil || closeErr != nil {
				_ = os.Remove(infoPath)
				return false, os.RemoveAll(absPath)
			}
			if err := os.Rename(absPath, dest); err == nil {
				return true, nil
			}
			_ = os.Remove(infoPath)
			return false, os.RemoveAll(absPath)
		}
		return false, os.RemoveAll(absPath)
	}
}

func uniqueTrashTarget(dir, base string) string {
	candidate := filepath.Join(dir, base)
	if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 2; i < 10000; i++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, time.Now().UnixNano(), ext))
}

func encodeTrashPath(absPath string) string {
	parts := strings.Split(filepath.ToSlash(absPath), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// moveToWindowsRecycleBin passes absPath through the environment (never string-
// interpolated into PowerShell source) with a bounded timeout so crafted
// torrent names with Unicode quotes cannot inject PowerShell commands.
func moveToWindowsRecycleBin(absPath string) error {
	st, err := os.Lstat(absPath)
	if err != nil {
		return err
	}
	method := "DeleteFile"
	if st.IsDir() {
		method = "DeleteDirectory"
	}
	script := "Add-Type -AssemblyName Microsoft.VisualBasic; " +
		"[Microsoft.VisualBasic.FileIO.FileSystem]::" + method +
		"($env:TORK_TRASH_PATH, [Microsoft.VisualBasic.FileIO.UIOption]::OnlyErrorDialogs, " +
		"[Microsoft.VisualBasic.FileIO.RecycleOption]::SendToRecycleBin, " +
		"[Microsoft.VisualBasic.FileIO.UICancelOption]::DoNothing)"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "TORK_TRASH_PATH="+absPath)
	return cmd.Run()
}
