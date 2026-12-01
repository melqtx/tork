//go:build darwin

package engine

import (
	"strings"

	"golang.org/x/sys/unix"
)

func bindSocketToInterface(fd uintptr, network, _ string, ifIndex int) error {
	if strings.Contains(network, "6") {
		return unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, ifIndex)
	}
	return unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, ifIndex)
}
