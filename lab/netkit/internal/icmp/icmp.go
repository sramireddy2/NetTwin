// Package icmp encodes and decodes the few ICMPv4 messages a prober needs: echo requests
// and replies, and the errors routers send back about them.
package icmp

import (
	"encoding/binary"
	"errors"
	"net/netip"
)

// Message types and the destination-unreachable codes that matter here (RFC 792, RFC 1812).
const (
	TypeEchoReply       = 0
	TypeDestUnreachable = 3
	TypeEcho            = 8
	TypeTimeExceeded    = 11

	CodeNetUnreachable  = 0
	CodeHostUnreachable = 1
	CodePortUnreachable = 3
	CodeFragNeeded      = 4
	CodeNetProhibited   = 9
	CodeHostProhibited  = 10
	CodeAdminProhibited = 13
)

const (
	headerLen     = 8
	ipv4HeaderMin = 20
	protoICMP     = 1
)

// ErrShort and ErrChecksum are what Parse returns for packets it cannot trust.
var (
	ErrShort    = errors.New("icmp: message shorter than its header")
	ErrChecksum = errors.New("icmp: bad checksum")
)

// Checksum is the Internet checksum (RFC 1071) of b. Over a message that already carries a
// correct checksum it returns 0.
func Checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// MarshalEcho builds an echo request with the given identifier, sequence number and payload.
func MarshalEcho(id, seq uint16, payload []byte) []byte {
	return marshalEcho(TypeEcho, id, seq, payload)
}

func marshalEcho(typ uint8, id, seq uint16, payload []byte) []byte {
	b := make([]byte, headerLen+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint16(b[4:], id)
	binary.BigEndian.PutUint16(b[6:], seq)
	copy(b[headerLen:], payload)
	binary.BigEndian.PutUint16(b[2:], Checksum(b))
	return b
}

// Quoted identifies the echo request an ICMP error is about. Routers quote the IP header
// and at least the first eight bytes of the packet they could not deliver, which for an
// echo request is exactly its identifier and sequence number.
type Quoted struct {
	Dst netip.Addr
	ID  uint16
	Seq uint16
}

// Message is a parsed ICMP message.
type Message struct {
	Type uint8
	Code uint8

	// Echo request and reply. Payload aliases the buffer given to Parse.
	ID      uint16
	Seq     uint16
	Payload []byte

	// Errors. MTU is the next-hop MTU of a "fragmentation needed" error and 0 otherwise.
	// Quoted is nil when the error is about something other than an echo request.
	MTU    int
	Quoted *Quoted
}

// Parse decodes an ICMP message (without the IP header in front of it) and verifies its
// checksum.
func Parse(b []byte) (Message, error) {
	if len(b) < headerLen {
		return Message{}, ErrShort
	}
	if Checksum(b) != 0 {
		return Message{}, ErrChecksum
	}
	m := Message{Type: b[0], Code: b[1]}
	switch m.Type {
	case TypeEcho, TypeEchoReply:
		m.ID = binary.BigEndian.Uint16(b[4:])
		m.Seq = binary.BigEndian.Uint16(b[6:])
		m.Payload = b[headerLen:]
	case TypeDestUnreachable, TypeTimeExceeded:
		if m.Type == TypeDestUnreachable && m.Code == CodeFragNeeded {
			m.MTU = int(binary.BigEndian.Uint16(b[6:]))
		}
		m.Quoted = parseQuoted(b[headerLen:])
	}
	return m, nil
}

// parseQuoted reads the IPv4 header and leading ICMP bytes an error message carries.
func parseQuoted(q []byte) *Quoted {
	if len(q) < ipv4HeaderMin || q[0]>>4 != 4 {
		return nil
	}
	ihl := int(q[0]&0x0f) * 4
	if ihl < ipv4HeaderMin || len(q) < ihl+headerLen || q[9] != protoICMP {
		return nil
	}
	inner := q[ihl:]
	if inner[0] != TypeEcho {
		return nil
	}
	dst, _ := netip.AddrFromSlice(q[16:20])
	return &Quoted{
		Dst: dst,
		ID:  binary.BigEndian.Uint16(inner[4:]),
		Seq: binary.BigEndian.Uint16(inner[6:]),
	}
}

// Kind names an error message the way an operator would: why the packet did not arrive.
// It returns "" for messages that are not errors.
func (m Message) Kind() string {
	switch m.Type {
	case TypeTimeExceeded:
		return "ttl_exceeded"
	case TypeDestUnreachable:
		switch m.Code {
		case CodeNetUnreachable:
			return "net_unreachable"
		case CodeHostUnreachable:
			return "host_unreachable"
		case CodePortUnreachable:
			return "port_unreachable"
		case CodeFragNeeded:
			return "frag_needed"
		case CodeNetProhibited, CodeHostProhibited, CodeAdminProhibited:
			return "admin_prohibited"
		default:
			return "unreachable"
		}
	}
	return ""
}
