package probe

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
)

// udpHeaderLen is the probe's own header inside each datagram: a token, then a sequence
// number.
const udpHeaderLen = tokenLen + 4

// UDPOptions configures a burst of datagrams sent to an echo service.
type UDPOptions struct {
	Count    int
	Interval time.Duration
	Timeout  time.Duration
	Size     int // datagram payload bytes
}

// UDPResult is what a burst of echoed datagrams measured. UDP has no handshake, so unlike
// ICMP and TCP this also shows reordering.
type UDPResult struct {
	Target     string  `json:"target"`
	Port       int     `json:"port"`
	Sent       int     `json:"sent"`
	Received   int     `json:"received"`
	Lost       int     `json:"lost"`
	LossPct    float64 `json:"loss_pct"`
	Duplicates int     `json:"duplicates,omitempty"`
	OutOfOrder int     `json:"out_of_order,omitempty"`
	RTT        *RTT    `json:"rtt_ms,omitempty"`
	Error      string  `json:"error,omitempty"`
}

type udpEvent struct {
	seq int
	at  time.Time
	err error
}

// UDPEcho sends numbered datagrams to an echo service at target:port and matches what
// comes back. A port with no listener answers with ICMP "port unreachable", which a
// connected UDP socket reports as a refused connection.
func UDPEcho(ctx context.Context, target netip.Addr, port int, opt UDPOptions) (*UDPResult, error) {
	if opt.Count < 1 || opt.Count > 65535 {
		return nil, errors.New("count must be between 1 and 65535")
	}
	if opt.Size < udpHeaderLen || opt.Size > 65000 {
		return nil, fmt.Errorf("size must be between %d and 65000", udpHeaderLen)
	}
	if opt.Interval <= 0 || opt.Timeout <= 0 {
		return nil, errors.New("interval and timeout must be positive")
	}
	conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(target, uint16(port))))
	if err != nil {
		return nil, fmt.Errorf("open UDP socket: %w", err)
	}
	defer conn.Close()

	payload := make([]byte, opt.Size)
	if _, err := rand.Read(payload[:tokenLen]); err != nil {
		return nil, err
	}
	token := bytes.Clone(payload[:tokenLen])

	events := make(chan udpEvent, 256)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(events)
		buf := make([]byte, 65535)
		for {
			n, err := conn.Read(buf)
			ev := udpEvent{at: time.Now()}
			switch {
			case err != nil && errors.Is(err, net.ErrClosed):
				return
			case err != nil:
				ev.err = err
			case n < udpHeaderLen || !bytes.HasPrefix(buf[:n], token):
				continue
			default:
				ev.seq = int(binary.BigEndian.Uint32(buf[tokenLen:]))
			}
			select {
			case events <- ev:
			case <-done:
				return
			}
		}
	}()

	res := &UDPResult{Target: target.String(), Port: port}
	b := newBurst(opt.Count)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	fatal := func(err error) {
		if res.Error == "" {
			res.Error = dialErrorKind(err)
			if res.Error == "refused" {
				res.Error = "port_unreachable"
			}
		}
		stop() // nothing listens there; more datagrams would only repeat the answer
	}

	run(ctx, b, opt.Interval, opt.Timeout,
		func(seq int) error {
			binary.BigEndian.PutUint32(payload[tokenLen:], uint32(seq))
			_, err := conn.Write(payload)
			return err
		},
		fatal,
		events,
		func(ev udpEvent) {
			if ev.err != nil {
				fatal(ev.err)
				return
			}
			b.reply(ev.seq, ev.at)
		},
	)

	res.Sent = b.next
	res.Received = b.received
	res.Lost = b.next - b.received
	res.LossPct = lossPct(b.next, b.received)
	res.Duplicates = b.duplicates
	res.OutOfOrder = b.outOfOrder
	res.RTT = summarise(b.samples())
	return res, nil
}
