//go:build !linux

package probe

import (
	"context"
	"errors"
	"net"
)

// setSendOptions exists so the package builds elsewhere; the twin's nodes are all Linux.
func setSendOptions(_ *net.IPConn, df bool, ttl int) error {
	if df || ttl > 0 {
		return errors.New("DF and TTL are only supported on Linux")
	}
	return nil
}

// listenDHCP exists so the package builds elsewhere: without a way to bind a socket to an
// interface there is no telling where a broadcast would go.
func listenDHCP(context.Context, string, int) (*net.UDPConn, error) {
	return nil, errors.New("the DHCP probe is only supported on Linux")
}
