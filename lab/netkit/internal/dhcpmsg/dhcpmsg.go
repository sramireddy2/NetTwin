// Package dhcpmsg reads and writes DHCP messages (RFC 2131) with the options a client
// needs to configure itself (RFC 2132): address, mask, router, name servers, lease time.
// It also gives a relay agent the few header fields it has to read and rewrite without
// decoding the rest.
package dhcpmsg

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
)

// BOOTP operations.
const (
	OpRequest uint8 = 1 // from a client
	OpReply   uint8 = 2 // from a server
)

// Type is the DHCP message type, option 53.
type Type uint8

const (
	Discover Type = 1
	Offer    Type = 2
	Request  Type = 3
	Decline  Type = 4
	Ack      Type = 5
	Nak      Type = 6
	Release  Type = 7
	Inform   Type = 8
)

func (t Type) String() string {
	names := [...]string{"", "DISCOVER", "OFFER", "REQUEST", "DECLINE", "ACK", "NAK", "RELEASE", "INFORM"}
	if int(t) < len(names) && t != 0 {
		return names[t]
	}
	return "TYPE" + string(rune('0'+t/100)) + string(rune('0'+t/10%10)) + string(rune('0'+t%10))
}

// Option codes used here.
const (
	optPad           = 0
	optSubnetMask    = 1
	optRouter        = 3
	optDNS           = 6
	optRequestedAddr = 50
	optLeaseTime     = 51
	optType          = 53
	optServerID      = 54
	optParamRequest  = 55
	optEnd           = 255
)

const (
	headerLen = 236 // the fixed BOOTP header, up to and including the boot file name
	fixedLen  = headerLen + 4
	// MinLen is the smallest message on the wire: BOOTP relays and old clients drop
	// anything shorter, so shorter messages are padded up to it.
	MinLen = 300
	// MaxHops is where a relay agent stops forwarding a request.
	MaxHops = 16

	flagBroadcast = 1 << 15
	hwEthernet    = 1
	hwLen         = 6
)

var magicCookie = [4]byte{99, 130, 83, 99}

// ErrMalformed is returned for any message that does not parse.
var ErrMalformed = errors.New("dhcpmsg: malformed message")

// HWAddr is an Ethernet address, the only kind of client the twin has.
type HWAddr [hwLen]byte

func (h HWAddr) String() string { return net.HardwareAddr(h[:]).String() }

// Message is one DHCP message. An address that is not set is the zero netip.Addr and is
// written as 0.0.0.0; 0.0.0.0 on the wire is read back as the zero netip.Addr.
type Message struct {
	Op        uint8
	Hops      uint8
	XID       uint32
	Secs      uint16
	Broadcast bool // the client cannot receive unicast yet and wants the reply broadcast

	ClientAddr netip.Addr // ciaddr: the address the client already uses
	YourAddr   netip.Addr // yiaddr: the address the server gives it
	NextServer netip.Addr // siaddr
	RelayAddr  netip.Addr // giaddr: the relay agent's address on the client's network
	ClientHW   HWAddr

	Type          Type
	SubnetMask    netip.Addr
	Routers       []netip.Addr
	DNS           []netip.Addr
	RequestedAddr netip.Addr
	LeaseSeconds  uint32
	ServerID      netip.Addr
	ParamRequest  []uint8
}

func appendAddr(b []byte, a netip.Addr) []byte {
	if !a.Is4() {
		return append(b, 0, 0, 0, 0)
	}
	v := a.As4()
	return append(b, v[:]...)
}

func readAddr(b []byte) netip.Addr {
	a := netip.AddrFrom4([4]byte(b[:4]))
	if a.IsUnspecified() {
		return netip.Addr{}
	}
	return a
}

func appendAddrOption(b []byte, code uint8, addrs ...netip.Addr) []byte {
	b = append(b, code, uint8(4*len(addrs)))
	for _, a := range addrs {
		b = appendAddr(b, a)
	}
	return b
}

// Marshal encodes the message. Options that are not set are left out.
func (m *Message) Marshal() ([]byte, error) {
	if m.Op != OpRequest && m.Op != OpReply {
		return nil, errors.New("dhcpmsg: op must be a request or a reply")
	}
	if m.Type < Discover || m.Type > Inform {
		return nil, errors.New("dhcpmsg: unknown message type")
	}
	// A list longer than this would not fit the one length byte of an option.
	if len(m.Routers) > 63 || len(m.DNS) > 63 || len(m.ParamRequest) > 255 {
		return nil, errors.New("dhcpmsg: option too long")
	}
	b := make([]byte, 0, MinLen)
	b = append(b, m.Op, hwEthernet, hwLen, m.Hops)
	b = binary.BigEndian.AppendUint32(b, m.XID)
	b = binary.BigEndian.AppendUint16(b, m.Secs)
	var flags uint16
	if m.Broadcast {
		flags = flagBroadcast
	}
	b = binary.BigEndian.AppendUint16(b, flags)
	b = appendAddr(b, m.ClientAddr)
	b = appendAddr(b, m.YourAddr)
	b = appendAddr(b, m.NextServer)
	b = appendAddr(b, m.RelayAddr)
	b = append(b, m.ClientHW[:]...)
	b = append(b, make([]byte, headerLen-len(b))...) // rest of chaddr, sname, file
	b = append(b, magicCookie[:]...)

	b = append(b, optType, 1, uint8(m.Type))
	if m.ServerID.IsValid() {
		b = appendAddrOption(b, optServerID, m.ServerID)
	}
	if m.RequestedAddr.IsValid() {
		b = appendAddrOption(b, optRequestedAddr, m.RequestedAddr)
	}
	if m.LeaseSeconds > 0 {
		b = append(b, optLeaseTime, 4)
		b = binary.BigEndian.AppendUint32(b, m.LeaseSeconds)
	}
	if m.SubnetMask.IsValid() {
		b = appendAddrOption(b, optSubnetMask, m.SubnetMask)
	}
	if len(m.Routers) > 0 {
		b = appendAddrOption(b, optRouter, m.Routers...)
	}
	if len(m.DNS) > 0 {
		b = appendAddrOption(b, optDNS, m.DNS...)
	}
	if len(m.ParamRequest) > 0 {
		b = append(b, optParamRequest, uint8(len(m.ParamRequest)))
		b = append(b, m.ParamRequest...)
	}
	b = append(b, optEnd)
	if len(b) < MinLen {
		b = append(b, make([]byte, MinLen-len(b))...)
	}
	return b, nil
}

func checkFixed(b []byte) error {
	if len(b) < fixedLen || [4]byte(b[headerLen:fixedLen]) != magicCookie {
		return ErrMalformed
	}
	if op := b[0]; op != OpRequest && op != OpReply {
		return ErrMalformed
	}
	if b[1] != hwEthernet || b[2] != hwLen {
		return ErrMalformed
	}
	return nil
}

// Parse decodes a message. Options it does not know are skipped; an option it does know
// with a length that cannot be right makes the whole message malformed, as does a message
// without a type. Options carried in the sname and file fields (option overload) are not
// read.
func Parse(b []byte) (*Message, error) {
	if err := checkFixed(b); err != nil {
		return nil, err
	}
	m := &Message{
		Op:         b[0],
		Hops:       b[3],
		XID:        binary.BigEndian.Uint32(b[4:8]),
		Secs:       binary.BigEndian.Uint16(b[8:10]),
		Broadcast:  binary.BigEndian.Uint16(b[10:12])&flagBroadcast != 0,
		ClientAddr: readAddr(b[12:16]),
		YourAddr:   readAddr(b[16:20]),
		NextServer: readAddr(b[20:24]),
		RelayAddr:  readAddr(b[24:28]),
		ClientHW:   HWAddr(b[28:34]),
	}
	opts := b[fixedLen:]
	for len(opts) > 0 {
		code := opts[0]
		if code == optEnd {
			break
		}
		if code == optPad {
			opts = opts[1:]
			continue
		}
		if len(opts) < 2 || len(opts) < 2+int(opts[1]) {
			return nil, ErrMalformed
		}
		value := opts[2 : 2+int(opts[1])]
		opts = opts[2+len(value):]
		if err := m.setOption(code, value); err != nil {
			return nil, err
		}
	}
	if m.Type == 0 {
		return nil, ErrMalformed
	}
	return m, nil
}

func (m *Message) setOption(code uint8, value []byte) error {
	one := func(dst *netip.Addr) error {
		if len(value) != 4 {
			return ErrMalformed
		}
		*dst = readAddr(value)
		return nil
	}
	list := func(dst *[]netip.Addr) error {
		if len(value) == 0 || len(value)%4 != 0 {
			return ErrMalformed
		}
		*dst = nil
		for ; len(value) > 0; value = value[4:] {
			*dst = append(*dst, netip.AddrFrom4([4]byte(value[:4])))
		}
		return nil
	}
	switch code {
	case optType:
		if len(value) != 1 || value[0] < uint8(Discover) || value[0] > uint8(Inform) {
			return ErrMalformed
		}
		m.Type = Type(value[0])
	case optSubnetMask:
		// A mask is kept even when it is 0.0.0.0, so that PrefixLen can call it wrong.
		if len(value) != 4 {
			return ErrMalformed
		}
		m.SubnetMask = netip.AddrFrom4([4]byte(value))
	case optRouter:
		return list(&m.Routers)
	case optDNS:
		return list(&m.DNS)
	case optRequestedAddr:
		return one(&m.RequestedAddr)
	case optServerID:
		return one(&m.ServerID)
	case optLeaseTime:
		if len(value) != 4 {
			return ErrMalformed
		}
		m.LeaseSeconds = binary.BigEndian.Uint32(value)
	case optParamRequest:
		m.ParamRequest = append([]uint8(nil), value...)
	}
	return nil
}

// Mask is the subnet mask with the given number of leading one bits.
func Mask(bits int) netip.Addr {
	var v uint32
	if bits > 0 {
		v = ^uint32(0) << (32 - min(bits, 32))
	}
	return netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, v)))
}

// PrefixLen is the number of leading one bits of a subnet mask. It reports false for an
// address that is not a mask: one with a zero bit before a one bit.
func PrefixLen(mask netip.Addr) (int, bool) {
	if !mask.Is4() {
		return 0, false
	}
	raw := mask.As4()
	v := binary.BigEndian.Uint32(raw[:])
	bits := 0
	for ; v&(1<<31) != 0; v <<= 1 {
		bits++
	}
	return bits, v == 0
}

// Envelope is what a relay agent reads of a message: who sent it, how far it has
// travelled and where the answer has to go.
type Envelope struct {
	Op         uint8
	Hops       uint8
	Broadcast  bool
	ClientAddr netip.Addr
	RelayAddr  netip.Addr
}

// ReadEnvelope reads the relay agent's fields of a message without decoding its options.
func ReadEnvelope(b []byte) (Envelope, error) {
	if err := checkFixed(b); err != nil {
		return Envelope{}, err
	}
	return Envelope{
		Op:         b[0],
		Hops:       b[3],
		Broadcast:  binary.BigEndian.Uint16(b[10:12])&flagBroadcast != 0,
		ClientAddr: readAddr(b[12:16]),
		RelayAddr:  readAddr(b[24:28]),
	}, nil
}

// Relayed returns a copy of a request as a relay agent forwards it: one more hop, and the
// agent's address in giaddr unless an earlier agent already put its own there. Everything
// else, options included, is carried over byte for byte.
func Relayed(b []byte, agent netip.Addr) ([]byte, error) {
	env, err := ReadEnvelope(b)
	if err != nil {
		return nil, err
	}
	if env.Op != OpRequest || env.Hops >= MaxHops || !agent.Is4() {
		return nil, ErrMalformed
	}
	out := append([]byte(nil), b...)
	out[3]++
	if !env.RelayAddr.IsValid() {
		v := agent.As4()
		copy(out[24:28], v[:])
	}
	return out, nil
}
