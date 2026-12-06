//go:build freebsd || openbsd || netbsd || dragonfly

package engine

import "fmt"

func bindSocketToInterface(_ uintptr, _, ifName string, _ int) error {
	return fmt.Errorf("torrent_interface %q is not supported on this BSD platform (failing closed)", ifName)
}
