package filemove

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

var moveCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 4<<20)
		return &buf
	},
}

// Rename atomically moves old to next without replacing an existing destination.
// When old and next live on different filesystems (EXDEV) or on platforms without
// a native exclusive-rename syscall, it falls back to a staged copy in next's
// directory, syncs, commits via exclusive rename, and removes the source.
func Rename(old, next string) error {
	err := renameNoReplace(old, next)
	if err == nil {
		return nil
	}
	if !isCrossDevice(err) {
		return err
	}
	return moveCrossDevice(old, next)
}

func moveCrossDevice(old, next string) error {
	if _, err := os.Lstat(next); err == nil {
		return &os.LinkError{Op: "rename", Old: old, New: next, Err: os.ErrExist}
	} else if !os.IsNotExist(err) {
		return err
	}

	srcInfo, err := os.Lstat(old)
	if err != nil {
		return err
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to move symlink %q across devices", old)
	}

	switch {
	case srcInfo.Mode().IsRegular():
		if err := stageCopyFileAndCommit(old, next, srcInfo.Mode().Perm()); err != nil {
			return err
		}
		return os.Remove(old)
	case srcInfo.IsDir():
		if err := stageCopyDirAndCommit(old, next, srcInfo.Mode().Perm()); err != nil {
			return err
		}
		return os.RemoveAll(old)
	default:
		return fmt.Errorf("refusing to move non-regular file %q across devices", old)
	}
}

func stageCopyFileAndCommit(src, dst string, perm os.FileMode) error {
	dstDir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dstDir, ".tork-move-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := copyFileContents(src, tmp); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	closed = true

	if err := commitStagedEntry(tmpPath, dst, false); err != nil {
		return err
	}
	committed = true
	return nil
}

func stageCopyDirAndCommit(src, dst string, perm os.FileMode) error {
	dstDir := filepath.Dir(dst)
	tmpDir, err := os.MkdirTemp(dstDir, ".tork-move-*")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if err := copyDirTree(src, tmpDir); err != nil {
		return err
	}
	if err := os.Chmod(tmpDir, perm); err != nil {
		return err
	}
	if err := commitStagedEntry(tmpDir, dst, true); err != nil {
		return err
	}
	committed = true
	return nil
}

func copyDirTree(srcRoot, dstRoot string) error {
	entries, err := os.ReadDir(srcRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(srcRoot, entry.Name())
		dstPath := filepath.Join(dstRoot, entry.Name())
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to move symlink %q across devices", srcPath)
		}
		switch {
		case info.IsDir():
			// Create with owner rwx first so nested files can be copied even if
			// the source directory is read-only; restore final mode afterward.
			if err := os.Mkdir(dstPath, info.Mode().Perm()|0o700); err != nil {
				return err
			}
			if err := copyDirTree(srcPath, dstPath); err != nil {
				return err
			}
			if err := os.Chmod(dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyRegularFile(srcPath, dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("refusing to move non-regular file %q across devices", srcPath)
		}
	}
	return nil
}

func copyRegularFile(src, dst string, perm os.FileMode) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm|0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = out.Close()
		}
	}()
	if err := copyFileContents(src, out); err != nil {
		return err
	}
	if err := out.Chmod(perm); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	closed = true
	return out.Close()
}

func copyFileContents(src string, dst *os.File) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	bufPtr := moveCopyBufPool.Get().(*[]byte)
	defer moveCopyBufPool.Put(bufPtr)
	_, err = io.CopyBuffer(dst, in, *bufPtr)
	return err
}

func commitStagedEntry(staged, dst string, isDir bool) error {
	err := renameNoReplace(staged, dst)
	if err == nil {
		return nil
	}
	if !isCrossDevice(err) {
		return err
	}
	// Platform without a native exclusive-rename syscall (rename_other):
	// for regular files, os.Link is atomic and fails with EEXIST if dst exists.
	if !isDir {
		if linkErr := os.Link(staged, dst); linkErr != nil {
			return linkErr
		}
		_ = os.Remove(staged)
		return nil
	}
	if _, statErr := os.Lstat(dst); statErr == nil {
		return &os.LinkError{Op: "rename", Old: staged, New: dst, Err: os.ErrExist}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return os.Rename(staged, dst)
}
