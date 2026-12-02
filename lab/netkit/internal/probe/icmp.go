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
	"sort"
	"syscall"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/icmp"
)

// tokenLen is how many payload bytes identify a probe's own echo replies. Every raw ICMP
// socket in a network namespace sees every reply, so with several probes running on one
// host the 16-bit identifier alone is not enough to tell them apart.
const tokenLen = 8

// ICMPOptions configures a burst of echo requests.
type ICMPOptions struct {
	Count    int
	Interval time.Duration
	Timeout  time.Duration // how long to wait after the last request
	Size     int           // payload bytes, as in ping -s
	DF       bool          // forbid fragmentation, to test the path MTU
	TTL      int           // 0 keeps the system default
}

// ICMPError is something a router or the destination said about lost probes.
type ICMPError struct {
	From  string `json:"from"`
	Kind  string `json:"kind"`
	MTU   int    `json:"mtu,omitempty"`
	Count int    `json:"count"`
}

// SendError is a reason the local host refused to send probes at all.
type SendError struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

// ICMPResult is what a burst of echo requests measured.
type ICMPResult struct {
	Target     string      `json:"target"`
	Sent       int         `json:"sent"`
	Received   int         `json:"received"`
	Lost       int         `json:"lost"`
	LossPct    float64     `json:"loss_pct"`
	Duplicates int         `json:"duplicates,omitempty"`
	RTT        *RTT        `json:"rtt_ms,omitempty"`
	Errors     []ICMPError `json:"errors,omitempty"`
	SendErrors []SendError `json:"send_errors,omitempty"`
}

type icmpEvent struct {
	seq  int
	at   time.Time
	err  bool
	from netip.Addr
	kind string
	mtu  int
}

// Ping sends opt.Count echo requests to target over a raw socket and reports the replies
// and the ICMP errors that came back instead. It needs CAP_NET_RAW.
func Ping(ctx context.Context, target netip.Addr, opt ICMPOptions) (*ICMPResult, error) {
	if !target.Is4() {
		return nil, errors.New("only IPv4 targets are supported")
	}
	if opt.Count < 1 || opt.Count > 65535 {
		return nil, errors.New("count must be between 1 and 65535")
	}
	if opt.Size < tokenLen || opt.Size > 65000 {
		return nil, fmt.Errorf("size must be between %d and 65000", tokenLen)
	}
	if opt.Interval <= 0 || opt.Timeout <= 0 {
		return nil, errors.New("interval and timeout must be positive")
	}

	pc, err := net.ListenPacket("ip4:icmp", "0.0.0.0")
	if err != nil {
		return nil, fmt.Errorf("open raw ICMP socket: %w", err)
	}
	defer pc.Close()
	conn := pc.(*net.IPConn)
	if err := setSendOptions(conn, opt.DF, opt.TTL); err != nil {
		return nil, fmt.Errorf("set socket options: %w", err)
	}

	payload := make([]byte, opt.Size)
	if _, err := rand.Read(payload[:tokenLen]); err != nil {
		return nil, err
	}
	token := payload[:tokenLen]
	id := binary.BigEndian.Uint16(token) // any 16 bits will do; the token does the matching

	// The reader turns every ICMP message that concerns this burst into an event. It ends
	// when the socket is closed on return.
	events := make(chan icmpEvent, 256)
	done := make(chan struct{})
	defer close(done)
	emit := func(ev icmpEvent) bool {
		select {
		case events <- ev:
			return true
		case <-done:
			return false
		}
	}
	go func() {
		defer close(events)
		buf := make([]byte, 65535)
		for {
			n, from, err := conn.ReadFrom(buf)
			at := time.Now()
			if err != nil {
				return
			}
			msg, err := icmp.Parse(buf[:n])
			if err != nil {
				continue
			}
			src, _ := netip.ParseAddr(from.String())
			var ev icmpEvent
			switch {
			case msg.Type == icmp.TypeEchoReply && msg.ID == id && bytes.HasPrefix(msg.Payload, token):
				ev = icmpEvent{seq: int(msg.Seq), at: at}
			case msg.Quoted != nil && msg.Quoted.ID == id && msg.Quoted.Dst == target:
				ev = icmpEvent{
					seq: int(msg.Quoted.Seq), at: at, err: true,
					from: src, kind: msg.Kind(), mtu: msg.MTU,
				}
			default:
				continue
			}
			if !emit(ev) {
				return
			}
		}
	}()

	type errKey struct {
		from netip.Addr
		kind string
		mtu  int
	}
	reported := map[errKey]int{}
	refused := map[string]int{}
	b := newBurst(opt.Count)
	dst := &net.IPAddr{IP: target.AsSlice()}

	run(ctx, b, opt.Interval, opt.Timeout,
		func(seq int) error {
			_, err := conn.WriteTo(icmp.MarshalEcho(id, uint16(seq), payload), dst)
			return err
		},
		func(err error) { refused[sendErrorKind(err)]++ },
		events,
		func(ev icmpEvent) {
			if !ev.err {
				b.reply(ev.seq, ev.at)
			} else if b.fail(ev.seq) {
				reported[errKey{ev.from, ev.kind, ev.mtu}]++
			}
		},
	)

	res := &ICMPResult{
		Target:     target.String(),
		Sent:       b.next,
		Received:   b.received,
		Lost:       b.next - b.received,
		LossPct:    lossPct(b.next, b.received),
		Duplicates: b.duplicates,
		RTT:        summarise(b.samples()),
	}
	for k, n := range reported {
		res.Errors = append(res.Errors, ICMPError{From: k.from.String(), Kind: k.kind, MTU: k.mtu, Count: n})
	}
	sort.Slice(res.Errors, func(i, j int) bool {
		a, c := res.Errors[i], res.Errors[j]
		return a.Count > c.Count || (a.Count == c.Count && a.From+a.Kind < c.From+c.Kind)
	})
	for kind, n := range refused {
		res.SendErrors = append(res.SendErrors, SendError{Kind: kind, Count: n})
	}
	sort.Slice(res.SendErrors, func(i, j int) bool { return res.SendErrors[i].Kind < res.SendErrors[j].Kind })
	return res, nil
}

// sendErrorKind names why the kernel would not send a probe.
func sendErrorKind(err error) string {
	switch {
	case errors.Is(err, syscall.EMSGSIZE):
		return "message_too_long" // larger than the interface or cached path MTU, with DF set
	case errors.Is(err, syscall.ENETUNREACH):
		return "network_unreachable" // no route
	case errors.Is(err, syscall.EHOSTUNREACH):
		return "host_unreachable" // no ARP answer from the next hop
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		return "not_permitted" // dropped by a local firewall rule
	}
	return err.Error()
}
