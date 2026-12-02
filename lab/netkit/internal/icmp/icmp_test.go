package icmp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"
)

func TestChecksumMatchesRFC1071Example(t *testing.T) {
	// The worked example in RFC 1071 section 3: the sum of these words is 0xddf2.
	data := []byte{0x00, 0x01, 0xf2, 0x03, 0xf4, 0xf5, 0xf6, 0xf7}
	if got, want := Checksum(data), ^uint16(0xddf2); got != want {
		t.Fatalf("Checksum = %#04x, want %#04x", got, want)
	}
}

func TestChecksumHandlesOddLengths(t *testing.T) {
	// A trailing byte is padded with a zero on the right, not the left.
	if got, want := Checksum([]byte{0x01, 0x02, 0x03}), ^uint16(0x0102+0x0300); got != want {
		t.Fatalf("Checksum = %#04x, want %#04x", got, want)
	}
}

func TestEchoRoundTrip(t *testing.T) {
	payload := []byte("nettwin-probe")
	pkt := MarshalEcho(0xbeef, 7, payload)
	if Checksum(pkt) != 0 {
		t.Fatal("a marshalled echo must checksum to zero")
	}
	m, err := Parse(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != TypeEcho || m.ID != 0xbeef || m.Seq != 7 || !bytes.Equal(m.Payload, payload) {
		t.Fatalf("unexpected message: %+v", m)
	}
	if m.Kind() != "" {
		t.Fatalf("an echo is not an error, got kind %q", m.Kind())
	}
}

func TestParseRejectsShortAndCorruptMessages(t *testing.T) {
	if _, err := Parse([]byte{8, 0, 0}); !errors.Is(err, ErrShort) {
		t.Fatalf("short message: got %v", err)
	}
	pkt := MarshalEcho(1, 1, []byte("abcd"))
	pkt[len(pkt)-1] ^= 0xff
	if _, err := Parse(pkt); !errors.Is(err, ErrChecksum) {
		t.Fatalf("corrupt message: got %v", err)
	}
}

// icmpError builds the error a router at some hop would send about an echo request from
// 10.0.10.10 to dst: an ICMP header, then the offending IP header and its first 8 bytes.
func icmpError(typ, code uint8, mtu uint16, dst netip.Addr, id, seq uint16, ipOptions int) []byte {
	ihl := ipv4HeaderMin + ipOptions
	quoted := make([]byte, ihl+headerLen)
	quoted[0] = 0x40 | uint8(ihl/4)
	quoted[8] = 1 // TTL as the router saw it
	quoted[9] = protoICMP
	copy(quoted[12:16], []byte{10, 0, 10, 10})
	copy(quoted[16:20], dst.AsSlice())
	copy(quoted[ihl:], MarshalEcho(id, seq, nil))

	b := make([]byte, headerLen+len(quoted))
	b[0], b[1] = typ, code
	binary.BigEndian.PutUint16(b[6:], mtu)
	copy(b[headerLen:], quoted)
	binary.BigEndian.PutUint16(b[2:], Checksum(b))
	return b
}

func TestParseErrorsRecoverTheProbeTheyAreAbout(t *testing.T) {
	dst := netip.MustParseAddr("198.51.100.10")
	cases := []struct {
		name      string
		typ, code uint8
		mtu       uint16
		ipOptions int
		kind      string
		wantMTU   int
	}{
		{"ttl exceeded in transit", TypeTimeExceeded, 0, 0, 0, "ttl_exceeded", 0},
		{"fragmentation needed", TypeDestUnreachable, CodeFragNeeded, 1400, 0, "frag_needed", 1400},
		{"host unreachable", TypeDestUnreachable, CodeHostUnreachable, 0, 0, "host_unreachable", 0},
		{"filtered", TypeDestUnreachable, CodeAdminProhibited, 0, 0, "admin_prohibited", 0},
		{"quoted header with options", TypeTimeExceeded, 0, 0, 8, "ttl_exceeded", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := Parse(icmpError(tc.typ, tc.code, tc.mtu, dst, 0x1234, 42, tc.ipOptions))
			if err != nil {
				t.Fatal(err)
			}
			if m.Kind() != tc.kind || m.MTU != tc.wantMTU {
				t.Fatalf("kind %q mtu %d, want %q %d", m.Kind(), m.MTU, tc.kind, tc.wantMTU)
			}
			if m.Quoted == nil || *m.Quoted != (Quoted{Dst: dst, ID: 0x1234, Seq: 42}) {
				t.Fatalf("quoted probe = %+v", m.Quoted)
			}
		})
	}
}

func TestParseIgnoresErrorsAboutOtherTraffic(t *testing.T) {
	dst := netip.MustParseAddr("10.0.40.10")
	pkt := icmpError(TypeDestUnreachable, CodePortUnreachable, 0, dst, 1, 1, 0)
	pkt[headerLen+9] = 17 // the undelivered packet was UDP, not one of our echoes
	binary.BigEndian.PutUint16(pkt[2:], 0)
	binary.BigEndian.PutUint16(pkt[2:], Checksum(pkt))
	m, err := Parse(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if m.Quoted != nil || m.Kind() != "port_unreachable" {
		t.Fatalf("got quoted %+v kind %q", m.Quoted, m.Kind())
	}

	truncated := icmpError(TypeTimeExceeded, 0, 0, dst, 1, 1, 0)[:headerLen+12]
	binary.BigEndian.PutUint16(truncated[2:], 0)
	binary.BigEndian.PutUint16(truncated[2:], Checksum(truncated))
	if m, err := Parse(truncated); err != nil || m.Quoted != nil {
		t.Fatalf("truncated quote: %+v, %v", m, err)
	}
}
