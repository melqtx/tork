//go:build linux

package engine

import "golang.org/x/sys/unix"

func bindSocketToInterface(fd uintptr, _, ifName string, _ int) error {
	return unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, ifName)
}
