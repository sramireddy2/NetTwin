// Package svc holds the small network services the twin's file server runs: a web
// endpoint, TCP and UDP echo, and an authoritative DNS responder for the lab's own names.
package svc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dnsmsg"
)

// answerTTL is short on purpose: a twin's addresses change when a scenario says so.
const answerTTL = 30

// Zone maps fully qualified names to their IPv4 addresses.
type Zone map[string][]netip.Addr

// ParseZone reads records written as name=address, the form the command line takes. A
// name may be given more than once to carry several addresses.
func ParseZone(records []string) (Zone, error) {
	zone := Zone{}
	for _, record := range records {
		name, value, ok := strings.Cut(record, "=")
		addr, err := netip.ParseAddr(value)
		if !ok || name == "" || err != nil || !addr.Is4() {
			return nil, fmt.Errorf("bad record %q: want name=IPv4 address", record)
		}
		key := dnsmsg.Normalise(name)
		zone[key] = append(zone[key], addr)
	}
	return zone, nil
}

// Answer builds the reply to one DNS query, or returns nil when the datagram should be
// dropped without an answer (too short to carry an id, or itself a response, which a
// server must never answer or two servers could ping-pong forever).
func (z Zone) Answer(query []byte) []byte {
	h, q, err := dnsmsg.ParseQuery(query)
	switch {
	case len(query) < 12 || h.Response:
		return nil
	case h.Opcode != 0:
		return dnsmsg.BuildError(h.ID, dnsmsg.RcodeNotImp)
	case err != nil:
		return dnsmsg.BuildError(h.ID, dnsmsg.RcodeFormErr)
	case q.Class != dnsmsg.ClassIN:
		return dnsmsg.BuildResponse(h.ID, q, dnsmsg.RcodeRefused, nil, answerTTL)
	}
	addrs, known := z[q.Name]
	switch {
	case !known:
		return dnsmsg.BuildResponse(h.ID, q, dnsmsg.RcodeNXDomain, nil, answerTTL)
	case q.Type != dnsmsg.TypeA:
		// The name exists and has no record of that type: NOERROR with no answers.
		return dnsmsg.BuildResponse(h.ID, q, dnsmsg.RcodeNoError, nil, answerTTL)
	}
	return dnsmsg.BuildResponse(h.ID, q, dnsmsg.RcodeNoError, addrs, answerTTL)
}

// An Answerer turns one DNS query into its reply, or nil to send nothing. A Zone is one;
// so is a Store, whose records can change while the responder runs.
type Answerer interface {
	Answer(query []byte) []byte
}

// ServeDNS answers queries arriving on pc from the zone until ctx ends.
func ServeDNS(ctx context.Context, pc net.PacketConn, zone Answerer, log *slog.Logger) error {
	return servePackets(ctx, pc, func(datagram []byte, from net.Addr) []byte {
		reply := zone.Answer(datagram)
		if reply == nil {
			log.Debug("dns: dropped datagram", "from", from.String(), "bytes", len(datagram))
		}
		return reply
	})
}

// ServeUDPEcho sends every datagram arriving on pc back to its sender until ctx ends.
func ServeUDPEcho(ctx context.Context, pc net.PacketConn) error {
	return servePackets(ctx, pc, func(datagram []byte, _ net.Addr) []byte { return datagram })
}

// servePackets is the receive loop of a datagram service: read one, answer one. The reply
// function may return nil to send nothing.
func servePackets(ctx context.Context, pc net.PacketConn, reply func([]byte, net.Addr) []byte) error {
	stop := context.AfterFunc(ctx, func() { pc.Close() })
	defer stop()
	buf := make([]byte, 65535)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if out := reply(buf[:n], from); out != nil {
			// A reply that cannot be sent says something about one client, not the service.
			_, _ = pc.WriteTo(out, from)
		}
	}
}
