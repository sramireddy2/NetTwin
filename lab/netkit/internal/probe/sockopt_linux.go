//go:build linux

package probe

import (
	"net"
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
