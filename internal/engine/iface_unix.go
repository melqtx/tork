//go:build unix

package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
)

// interfaceBinding pins outbound TCP/UDP sockets and listeners strictly to one
// named network interface (e.g. utun3, wg0) so traffic fails closed if the VPN
// interface drops.
type interfaceBinding struct {
	name  string
	index int
	ipv4  net.IP
	ipv6  net.IP
}

func resolveInterfaceBinding(name string) (*interfaceBinding, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return nil, fmt.Errorf("torrent_interface %q unavailable: %w", name, err)
	}
	if ifi.Flags&net.FlagUp == 0 {
		return nil, fmt.Errorf("torrent_interface %q is down", name)
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil, fmt.Errorf("torrent_interface %q addresses: %w", name, err)
	}
	b := &interfaceBinding{name: name, index: ifi.Index}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			continue
		}
		if v4 := ip.To4(); v4 != nil {
			if b.ipv4 == nil {
				b.ipv4 = v4
			}
		} else if b.ipv6 == nil {
			b.ipv6 = ip
		}
	}
	if b.ipv4 == nil && b.ipv6 == nil {
		return nil, fmt.Errorf("torrent_interface %q has no routable IP address (VPN may be disconnected)", name)
	}
	return b, nil
}

func (b *interfaceBinding) listenHost(network string) string {
	if strings.Contains(network, "6") {
		if b.ipv6 != nil {
			return b.ipv6.String()
		}
		return ""
	}
	if b.ipv4 != nil {
		return b.ipv4.String()
	}
	if b.ipv6 != nil {
		return b.ipv6.String()
	}
	return ""
}

func (b *interfaceBinding) control(network, _ string, c syscall.RawConn) error {
	var sockErr error
	err := c.Control(func(fd uintptr) {
		sockErr = bindSocketToInterface(fd, network, b.name, b.index)
	})
	if err != nil {
		return err
	}
	return sockErr
}

func (b *interfaceBinding) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	// Narrow generic "tcp"/"udp" to an address family available on this interface
	// so we never bind an IPv4 LocalAddr to an IPv6 destination (or leak IPv4
	// when the interface is IPv6-only).
	useV6 := strings.Contains(network, "6")
	useV4 := strings.Contains(network, "4")
	if useV6 && b.ipv6 == nil {
		return nil, fmt.Errorf("torrent_interface %q has no IPv6 address", b.name)
	}
	if useV4 && b.ipv4 == nil {
		return nil, fmt.Errorf("torrent_interface %q has no IPv4 address", b.name)
	}
	var ip net.IP
	switch {
	case useV6:
		ip = b.ipv6
	case useV4:
		ip = b.ipv4
	case b.ipv4 != nil:
		ip = b.ipv4
		if network == "tcp" || network == "udp" {
			network += "4"
		}
	default:
		ip = b.ipv6
		if network == "tcp" || network == "udp" {
			network += "6"
		}
	}

	d := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   b.control,
	}
	if ip != nil {
		if strings.HasPrefix(network, "udp") {
			d.LocalAddr = &net.UDPAddr{IP: ip}
		} else if strings.HasPrefix(network, "tcp") {
			d.LocalAddr = &net.TCPAddr{IP: ip}
		}
	}
	return d.DialContext(ctx, network, addr)
}

func (b *interfaceBinding) listenPacket(network, _ string) (net.PacketConn, error) {
	host := b.listenHost(network)
	if host == "" {
		return nil, fmt.Errorf("torrent_interface %q has no address for %s", b.name, network)
	}
	lc := net.ListenConfig{Control: b.control}
	return lc.ListenPacket(context.Background(), network, net.JoinHostPort(host, "0"))
}

func (b *interfaceBinding) httpClient(timeout, headerTimeout time.Duration) *http.Client {
	tr := &http.Transport{
		DialContext:           b.dialContext,
		ResponseHeaderTimeout: headerTimeout,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// Dial satisfies torrent.Dialer so outbound TCP peer dials stay pinned to the
// VPN interface when DisableTCP turns off anacrolix's default unbound TCP dialer.
func (b *interfaceBinding) Dial(ctx context.Context, addr string) (net.Conn, error) {
	return b.dialContext(ctx, "tcp", addr)
}

func (b *interfaceBinding) DialerNetwork() string { return "tcp" }

func applyInterfaceBinding(cc *torrent.ClientConfig, ifaceName string) (*interfaceBinding, error) {
	b, err := resolveInterfaceBinding(ifaceName)
	if err != nil || b == nil {
		return nil, err
	}
	cc.ListenHost = b.listenHost
	cc.HTTPDialContext = b.dialContext
	cc.TrackerDialContext = b.dialContext
	cc.TrackerListenPacket = b.listenPacket
	cc.NoDefaultPortForwarding = true
	// Disable anacrolix's unbound default TCP dialer; bindClient attaches b as
	// the sole outbound TCP dialer pinned to this interface.
	cc.DisableTCP = true
	if b.ipv4 == nil {
		cc.DisableIPv4 = true
	}
	if b.ipv6 == nil {
		cc.DisableIPv6 = true
	}
	return b, nil
}

func (b *interfaceBinding) bindClient(client *torrent.Client) {
	if b == nil || client == nil {
		return
	}
	client.AddDialer(b)
}
