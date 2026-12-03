//go:build linux

package probe

import (
	"context"
	"net"
	"strconv"
	"syscall"
)

// setSendOptions sets the IP-level options of a raw socket: DF on every packet, with the
// kernel refusing anything larger than the path MTU, and the initial TTL.
func setSendOptions(conn *net.IPConn, df bool, ttl int) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var optErr error
	err = raw.Control(func(fd uintptr) {
		if df {
			optErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP,
				syscall.IP_MTU_DISCOVER, syscall.IP_PMTUDISC_DO)
			if optErr != nil {
				return
			}
		}
		if ttl > 0 {
			optErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TTL, ttl)
		}
	})
	if err != nil {
		return err
	}
	return optErr
}

// listenDHCP opens the socket a DHCP client talks on: bound to one interface, because a
// broadcast has no route and would otherwise leave by whichever interface the kernel
// picks, and allowed to send broadcasts. The address may be shared, so two probes on one
// host do not lock each other out; each tells its own answers by transaction id.
func listenDHCP(ctx context.Context, iface string, port int) (*net.UDPConn, error) {
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optErr error
		err := raw.Control(func(fd uintptr) {
			optErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			if optErr == nil {
				optErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
			}
			if optErr == nil {
				optErr = syscall.BindToDevice(int(fd), iface)
			}
		})
		if err != nil {
			return err
		}
		return optErr
	}}
	pc, err := config.ListenPacket(ctx, "udp4", ":"+strconv.Itoa(port))
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}
