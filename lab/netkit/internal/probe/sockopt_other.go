//go:build !linux

package probe

import (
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
