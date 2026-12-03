package dhcpmsg

import (
	"errors"
	"net/netip"
	"reflect"
	"testing"
)

func ip(s string) netip.Addr { return netip.MustParseAddr(s) }

func offer() *Message {
	return &Message{
		Op: OpReply, Hops: 1, XID: 0xdecafbad, Secs: 3, Broadcast: true,
		YourAddr: ip("10.0.10.100"), RelayAddr: ip("10.0.10.1"),
		ClientHW: HWAddr{0xaa, 0xc1, 0xab, 0x01, 0x02, 0x03},
		Type:     Offer, SubnetMask: ip("255.255.255.0"),
		Routers: []netip.Addr{ip("10.0.10.1")}, DNS: []netip.Addr{ip("10.0.40.10"), ip("10.0.40.11")},
		LeaseSeconds: 3600, ServerID: ip("10.0.40.10"),
	}
}

func TestMessageSurvivesARoundTrip(t *testing.T) {
	request := &Message{
		Op: OpRequest, XID: 7, ClientAddr: ip("10.0.10.100"),
		ClientHW: HWAddr{2, 0, 0, 0, 0, 1}, Type: Request,
		RequestedAddr: ip("10.0.10.100"), ServerID: ip("10.0.40.10"),
		ParamRequest: []uint8{1, 3, 6, 51, 54},
	}
	for _, want := range []*Message{offer(), request} {
		wire, err := want.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if len(wire) < MinLen {
			t.Fatalf("%s is %d bytes on the wire, less than the BOOTP minimum", want.Type, len(wire))
		}
		got, err := Parse(wire)
		if err != nil {
			t.Fatalf("%s: %v", want.Type, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round trip changed the message:\n got %+v\nwant %+v", got, want)
		}
	}
}

func TestUnsetAddressesAreZeroOnTheWireAndUnsetAgainWhenRead(t *testing.T) {
	wire, err := (&Message{Op: OpRequest, Type: Discover}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	for i := 12; i < 28; i++ {
		if wire[i] != 0 {
			t.Fatalf("byte %d of the address fields is %d", i, wire[i])
		}
	}
	got, err := Parse(wire)
	if err != nil {
		t.Fatal(err)
	}
	if got.ClientAddr.IsValid() || got.YourAddr.IsValid() || got.RelayAddr.IsValid() || got.ServerID.IsValid() {
		t.Fatalf("0.0.0.0 was read as a set address: %+v", got)
	}
}

func TestMarshalRefusesWhatIsNotAMessage(t *testing.T) {
	for name, m := range map[string]*Message{
		"no op":   {Type: Discover},
		"no type": {Op: OpRequest},
		"type 9":  {Op: OpRequest, Type: 9},
	} {
		if _, err := m.Marshal(); err == nil {
			t.Errorf("%s: marshalled", name)
		}
	}
}

func TestParseSkipsOptionsItDoesNotKnowAndPadding(t *testing.T) {
	wire, _ := (&Message{Op: OpRequest, XID: 1, Type: Discover}).Marshal()
	// Rewrite the options: padding, an unknown option, the type, a host name, then the end.
	opts := []byte{optPad, optPad, 12, 3, 'h', '1', '0', optType, 1, uint8(Discover), 60, 2, 'x', 'y', optEnd}
	wire = append(wire[:fixedLen], opts...)
	got, err := Parse(wire)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != Discover || got.XID != 1 {
		t.Fatalf("got %+v", got)
	}
	// The end option is optional when the options run to the end of the datagram.
	if _, err := Parse(wire[:len(wire)-1]); err != nil {
		t.Fatalf("without the end option: %v", err)
	}
}

func TestParseFailsClosed(t *testing.T) {
	good, _ := offer().Marshal()
	if _, err := Parse(good); err != nil {
		t.Fatal(err)
	}
	// Every message cut short inside its options or before them is malformed or, when the
	// cut falls on an option boundary before the type, at least never a wrong answer.
	end := fixedLen
	for good[end] != optEnd {
		end += 2 + int(good[end+1])
	}
	for n := 0; n < end; n++ {
		m, err := Parse(good[:n])
		if err == nil && (m.Type != Offer || n < fixedLen+3) {
			t.Fatalf("a message cut to %d bytes parsed as %+v", n, m)
		}
		if err != nil && !errors.Is(err, ErrMalformed) {
			t.Fatalf("cut to %d bytes: %v", n, err)
		}
	}

	corrupt := func(name string, change func(b []byte)) {
		b := append([]byte(nil), good...)
		change(b)
		if _, err := Parse(b); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	corrupt("bad cookie", func(b []byte) { b[headerLen] = 0 })
	corrupt("op 3", func(b []byte) { b[0] = 3 })
	corrupt("token ring", func(b []byte) { b[1] = 6 })
	corrupt("hardware length 16", func(b []byte) { b[2] = 16 })
	corrupt("type of length 2", func(b []byte) { b[fixedLen+1] = 2 })
	corrupt("type 0", func(b []byte) { b[fixedLen+2] = 0 })
	corrupt("option longer than the message", func(b []byte) {
		copy(b[fixedLen:], []byte{optType, 1, uint8(Offer), optRouter, 250})
	})

	options := func(name string, opts ...byte) {
		b := append(append([]byte(nil), good[:fixedLen]...), opts...)
		if _, err := Parse(b); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	options("no type at all", optEnd)
	options("mask of 3 bytes", optType, 1, 2, optSubnetMask, 3, 255, 255, 255, optEnd)
	options("router of 5 bytes", optType, 1, 2, optRouter, 5, 10, 0, 10, 1, 9, optEnd)
	options("router list with nothing in it", optType, 1, 2, optRouter, 0, optEnd)
	options("lease time of 2 bytes", optType, 1, 2, optLeaseTime, 2, 0, 60, optEnd)
	options("server id of 6 bytes", optType, 1, 2, optServerID, 6, 1, 2, 3, 4, 5, 6, optEnd)
	options("option with no length byte", optType, 1, 2, optDNS)
}

func TestMaskAndPrefixLenAgree(t *testing.T) {
	for bits := 0; bits <= 32; bits++ {
		got, ok := PrefixLen(Mask(bits))
		if !ok || got != bits {
			t.Fatalf("/%d: mask %s reads back as /%d (%v)", bits, Mask(bits), got, ok)
		}
	}
	if Mask(24) != ip("255.255.255.0") || Mask(30) != ip("255.255.255.252") {
		t.Fatalf("masks: %s %s", Mask(24), Mask(30))
	}
	for _, bad := range []string{"255.0.255.0", "0.255.255.255", "255.255.255.1"} {
		if bits, ok := PrefixLen(ip(bad)); ok {
			t.Errorf("%s was accepted as a /%d mask", bad, bits)
		}
	}
	if _, ok := PrefixLen(netip.Addr{}); ok {
		t.Error("no mask at all was accepted")
	}
}

func TestRelayedAddsAHopAndTheAgentAddressAndTouchesNothingElse(t *testing.T) {
	discover, _ := (&Message{Op: OpRequest, XID: 9, Broadcast: true, ClientHW: HWAddr{2, 0, 0, 0, 0, 9}, Type: Discover}).Marshal()
	// An option this package does not know has to survive the relay.
	discover = append(discover[:fixedLen], optType, 1, uint8(Discover), 61, 3, 1, 2, 3, optEnd)

	out, err := Relayed(discover, ip("10.0.10.1"))
	if err != nil {
		t.Fatal(err)
	}
	env, err := ReadEnvelope(out)
	if err != nil {
		t.Fatal(err)
	}
	if env.Hops != 1 || env.RelayAddr != ip("10.0.10.1") || !env.Broadcast || env.Op != OpRequest {
		t.Fatalf("envelope after one relay: %+v", env)
	}
	for i := range discover {
		changed := i == 3 || (i >= 24 && i < 28)
		if !changed && out[i] != discover[i] {
			t.Fatalf("byte %d changed from %d to %d", i, discover[i], out[i])
		}
	}
	if discover[3] != 0 {
		t.Fatal("the original datagram was modified")
	}

	// A second agent leaves the first one's address alone and counts another hop.
	again, err := Relayed(out, ip("10.0.99.1"))
	if err != nil {
		t.Fatal(err)
	}
	if env, _ := ReadEnvelope(again); env.Hops != 2 || env.RelayAddr != ip("10.0.10.1") {
		t.Fatalf("envelope after two relays: %+v", env)
	}
}

func TestRelayedRefusesRepliesLoopsAndGarbage(t *testing.T) {
	reply, _ := offer().Marshal()
	if _, err := Relayed(reply, ip("10.0.10.1")); err == nil {
		t.Error("a reply was relayed towards the server")
	}
	looping, _ := (&Message{Op: OpRequest, Hops: MaxHops, Type: Discover}).Marshal()
	if _, err := Relayed(looping, ip("10.0.10.1")); err == nil {
		t.Error("a request at the hop limit was relayed again")
	}
	request, _ := (&Message{Op: OpRequest, Type: Discover}).Marshal()
	if _, err := Relayed(request, netip.Addr{}); err == nil {
		t.Error("a request was relayed without an agent address")
	}
	if _, err := Relayed([]byte("not dhcp"), ip("10.0.10.1")); err == nil {
		t.Error("garbage was relayed")
	}
	if _, err := ReadEnvelope(request[:100]); !errors.Is(err, ErrMalformed) {
		t.Errorf("a truncated header: err = %v", err)
	}
}

func TestTypeNames(t *testing.T) {
	if Discover.String() != "DISCOVER" || Nak.String() != "NAK" || Type(42).String() != "TYPE042" {
		t.Fatalf("%s %s %s", Discover, Nak, Type(42))
	}
}
