//go:build !linux && !darwin && !windows

package filemove

import "errors"

var errUnsupportedRename = errors.New("safe file moves are unsupported on this platform")

func renameNoReplace(_, _ string) error {
	return errUnsupportedRename
}

func isCrossDevice(err error) bool {
	return errors.Is(err, errUnsupportedRename)
}
