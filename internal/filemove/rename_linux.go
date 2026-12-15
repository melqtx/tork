package filemove

import (
	"errors"

	"golang.org/x/sys/unix"
)

func renameNoReplace(old, next string) error {
	return unix.Renameat2(unix.AT_FDCWD, old, unix.AT_FDCWD, next, unix.RENAME_NOREPLACE)
}

func isCrossDevice(err error) bool {
	return errors.Is(err, unix.EXDEV)
}
