package filemove

import (
	"errors"

	"golang.org/x/sys/windows"
)

func renameNoReplace(old, next string) error {
	from, err := windows.UTF16PtrFromString(old)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(next)
	if err != nil {
		return err
	}
	return windows.MoveFile(from, to)
}

func isCrossDevice(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE)
}
