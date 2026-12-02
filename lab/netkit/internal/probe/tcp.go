package probe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"syscall"
	"time"
)

// TCPResult is the outcome of one TCP connection attempt.
type TCPResult struct {
	Target    string  `json:"target"`
	Port      int     `json:"port"`
	Open      bool    `json:"open"`
	ConnectMS float64 `json:"connect_ms,omitempty"`
	Error     string  `json:"error,omitempty"`
}

// TCPConnect completes a TCP handshake with target:port and closes the connection. It
// tells a closed port (the host answered with a reset) from a silent one (nothing came
// back before the timeout) from an unreachable one (a router said so).
func TCPConnect(ctx context.Context, target netip.Addr, port int, timeout time.Duration) *TCPResult {
	res := &TCPResult{Target: target.String(), Port: port}
	dialer := net.Dialer{Timeout: timeout}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp4", netip.AddrPortFrom(target, uint16(port)).String())
	if err != nil {
		res.Error = dialErrorKind(err)
		return res
	}
	res.Open = true
	res.ConnectMS = ms(time.Since(start))
	conn.Close()
	return res
}

// dialErrorKind names why a connection or datagram exchange failed.
func dialErrorKind(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "unreachable"
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	}
	return err.Error()
}
