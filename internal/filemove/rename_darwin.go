package filemove

import (
	"errors"

	"golang.org/x/sys/unix"
)

func renameNoReplace(old, next string) error {
	return unix.RenamexNp(old, next, unix.RENAME_EXCL)
}

func isCrossDevice(err error) bool {
	return errors.Is(err, unix.EXDEV)
}
