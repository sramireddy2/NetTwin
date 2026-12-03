//go:build !linux

package svc

import (
	"errors"
	"net"
	"net/netip"
)

// The relay agent needs to know which interface a broadcast arrived on, which is done
// with Linux socket options. These exist so the package builds elsewhere; the twin's
// nodes are all Linux.
var errRelayNeedsLinux = errors.New("the DHCP relay agent only runs on Linux")

func listenRelay(string) (*net.UDPConn, error) { return nil, errRelayNeedsLinux }

func readWithInterface(*net.UDPConn, []byte, []byte) (int, int, netip.AddrPort, error) {
	return 0, 0, netip.AddrPort{}, errRelayNeedsLinux
}

func writeVia(*net.UDPConn, []byte, netip.AddrPort, int, netip.Addr) error {
	return errRelayNeedsLinux
}
