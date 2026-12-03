package svc

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dhcpmsg"
)

func ip(s string) netip.Addr { return netip.MustParseAddr(s) }

func mustPool(t *testing.T, subnet, addrRange, router string, dns ...string) Pool {
	t.Helper()
	pool, err := NewPool(subnet, PoolSpec{Range: addrRange, Router: router, DNS: dns})
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func corpPool(t *testing.T) Pool {
	return mustPool(t, "10.0.10.0/24", "10.0.10.100-10.0.10.102", "10.0.10.1", "10.0.40.10")
}

func TestNewPoolChecksWhatItIsGivenAndFillsInTheLease(t *testing.T) {
	pool := corpPool(t)
	want := PoolSpec{Range: "10.0.10.100-10.0.10.102", Router: "10.0.10.1", DNS: []string{"10.0.40.10"}, LeaseS: 3600}
	if got := pool.Spec(); !reflect.DeepEqual(got, want) {
		t.Fatalf("spec: %+v", got)
	}
	// A router or name server outside the subnet is a mistake the server lets you make.
	if _, err := NewPool("10.0.10.0/24", PoolSpec{Range: "10.0.10.5-10.0.10.5", Router: "10.0.20.1", DNS: []string{"192.0.2.53"}, LeaseS: 60}); err != nil {
		t.Fatalf("a pool with a router on another network: %v", err)
	}

	ok := PoolSpec{Range: "10.0.10.100-10.0.10.199", Router: "10.0.10.1"}
	bad := map[string]struct {
		subnet string
		change func(*PoolSpec)
	}{
		"not a subnet":           {"corp", nil},
		"IPv6":                   {"2001:db8::/64", nil},
		"host bits set":          {"10.0.10.1/24", nil},
		"too small a subnet":     {"10.0.10.0/31", nil},
		"no range":               {"10.0.10.0/24", func(s *PoolSpec) { s.Range = "" }},
		"half a range":           {"10.0.10.0/24", func(s *PoolSpec) { s.Range = "10.0.10.100" }},
		"backwards":              {"10.0.10.0/24", func(s *PoolSpec) { s.Range = "10.0.10.9-10.0.10.5" }},
		"outside the subnet":     {"10.0.10.0/24", func(s *PoolSpec) { s.Range = "10.0.11.100-10.0.11.199" }},
		"network address":        {"10.0.10.0/24", func(s *PoolSpec) { s.Range = "10.0.10.0-10.0.10.9" }},
		"broadcast address":      {"10.0.10.0/24", func(s *PoolSpec) { s.Range = "10.0.10.250-10.0.10.255" }},
		"too many addresses":     {"10.0.0.0/16", func(s *PoolSpec) { s.Range = "10.0.0.1-10.0.8.1" }},
		"no router":              {"10.0.10.0/24", func(s *PoolSpec) { s.Router = "" }},
		"router 0.0.0.0":         {"10.0.10.0/24", func(s *PoolSpec) { s.Router = "0.0.0.0" }},
		"name server twice":      {"10.0.10.0/24", func(s *PoolSpec) { s.DNS = []string{"10.0.40.10", "10.0.40.10"} }},
		"four name servers":      {"10.0.10.0/24", func(s *PoolSpec) { s.DNS = []string{"10.1.1.1", "10.1.1.2", "10.1.1.3", "10.1.1.4"} }},
		"name server not an IP":  {"10.0.10.0/24", func(s *PoolSpec) { s.DNS = []string{"srv"} }},
		"lease of ten seconds":   {"10.0.10.0/24", func(s *PoolSpec) { s.LeaseS = 10 }},
		"lease of a whole month": {"10.0.10.0/24", func(s *PoolSpec) { s.LeaseS = 30 * 24 * 3600 }},
	}
	for name, c := range bad {
		spec := ok
		if c.change != nil {
			c.change(&spec)
		}
		if _, err := NewPool(c.subnet, spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParsePoolWords(t *testing.T) {
	got, err := ParsePoolWords(strings.Fields("range=10.0.10.100-10.0.10.199 router=10.0.10.1 dns=10.0.40.10,10.0.40.11 lease=600"))
	want := PoolSpec{Range: "10.0.10.100-10.0.10.199", Router: "10.0.10.1", DNS: []string{"10.0.40.10", "10.0.40.11"}, LeaseS: 600}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Without name servers the list is empty, not missing, so it is written as [].
	got, err = ParsePoolWords(strings.Fields("range=10.0.20.100-10.0.20.199 router=10.0.20.1"))
	if err != nil || got.DNS == nil || len(got.DNS) != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, words := range []string{"range", "colour=blue", "range=a range=b", "router=", "lease=soon", "lease=-5"} {
		if _, err := ParsePoolWords(strings.Fields(words)); err == nil {
			t.Errorf("%q was accepted", words)
		}
	}
}

func TestPoolsTrackWhatDiffersFromTheirStart(t *testing.T) {
	corp := corpPool(t)
	guest := mustPool(t, "10.0.20.0/24", "10.0.20.100-10.0.20.199", "10.0.20.1")
	pools := NewPools(corp, guest)
	if changed := pools.Changed(); len(changed) != 0 {
		t.Fatalf("fresh pools have changes: %v", changed)
	}

	pools.Set(mustPool(t, "10.0.10.0/24", "10.0.10.100-10.0.10.102", "10.0.10.254", "10.0.40.10"))
	if err := pools.Delete("10.0.20.0/24"); err != nil {
		t.Fatal(err)
	}
	pools.Set(mustPool(t, "10.0.30.0/24", "10.0.30.10-10.0.30.20", "10.0.30.1"))
	changed := pools.Changed()
	if len(changed) != 3 || changed["10.0.10.0/24"].Router != "10.0.10.254" ||
		changed["10.0.20.0/24"] != nil || changed["10.0.30.0/24"] == nil {
		t.Fatalf("changed: %v", changed)
	}
	if _, ok := changed["10.0.20.0/24"]; !ok {
		t.Fatal("a deleted pool is not listed")
	}
	// A deleted pool is written as null, which is how a snapshot tells it from an edit.
	text, _ := json.Marshal(changed)
	if !strings.Contains(string(text), `"10.0.20.0/24":null`) {
		t.Fatalf("as JSON: %s", text)
	}

	// Setting a pool to what it was is not a change, whichever way it is written.
	pools.Set(mustPool(t, "10.0.10.0/24", "10.0.10.100-10.0.10.102", "10.0.10.1", "10.0.40.10"))
	if err := pools.Reset("10.0.20.0/24"); err != nil {
		t.Fatal(err)
	}
	if err := pools.Reset("10.0.30.0/24"); err != nil {
		t.Fatal(err)
	}
	if changed := pools.Changed(); len(changed) != 0 {
		t.Fatalf("after putting everything back: %v", changed)
	}
	if err := pools.Delete("10.0.10.7/24"); err == nil {
		t.Fatal("deleted a pool by something that is not a subnet")
	}

	// The order of the name servers is part of the pool.
	pools.Set(mustPool(t, "10.0.20.0/24", "10.0.20.100-10.0.20.199", "10.0.20.1", "10.1.1.1", "10.1.1.2"))
	swapped := NewPools(mustPool(t, "10.0.20.0/24", "10.0.20.100-10.0.20.199", "10.0.20.1", "10.1.1.2", "10.1.1.1"))
	swapped.Set(mustPool(t, "10.0.20.0/24", "10.0.20.100-10.0.20.199", "10.0.20.1", "10.1.1.1", "10.1.1.2"))
	if len(swapped.Changed()) != 1 {
		t.Fatal("swapping the name servers was not a change")
	}
}

func TestPoolsFindTheMostSpecificSubnet(t *testing.T) {
	pools := NewPools(
		mustPool(t, "10.0.0.0/16", "10.0.0.10-10.0.0.20", "10.0.0.1"),
		mustPool(t, "10.0.10.0/24", "10.0.10.100-10.0.10.102", "10.0.10.1"),
	)
	if pool, ok := pools.For(ip("10.0.10.1")); !ok || pool.Subnet.Bits() != 24 {
		t.Fatalf("10.0.10.1: %+v %v", pool, ok)
	}
	if pool, ok := pools.For(ip("10.0.99.1")); !ok || pool.Subnet.Bits() != 16 {
		t.Fatalf("10.0.99.1: %+v %v", pool, ok)
	}
	if _, ok := pools.For(ip("192.0.2.1")); ok {
		t.Fatal("found a pool for an address no subnet holds")
	}
}

// clock is a time source a test moves by hand.
type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

func testServer(t *testing.T, pools ...Pool) (*DHCPServer, *clock) {
	t.Helper()
	c := &clock{at: time.Unix(1_700_000_000, 0)}
	server := NewDHCPServer(NewPools(pools...), quiet)
	server.now = c.now
	return server, c
}

var (
	serverAddr = netip.MustParseAddr("10.0.40.10")
	corpRelay  = netip.MustParseAddr("10.0.10.1")
)

func hw(last byte) dhcpmsg.HWAddr { return dhcpmsg.HWAddr{0xaa, 0xc1, 0xab, 0, 0, last} }

func discover(client dhcpmsg.HWAddr, relay netip.Addr) *dhcpmsg.Message {
	return &dhcpmsg.Message{Op: dhcpmsg.OpRequest, XID: 77, Broadcast: true, RelayAddr: relay, ClientHW: client, Type: dhcpmsg.Discover}
}

func request(client dhcpmsg.HWAddr, relay, addr netip.Addr) *dhcpmsg.Message {
	return &dhcpmsg.Message{
		Op: dhcpmsg.OpRequest, XID: 77, Broadcast: true, RelayAddr: relay, ClientHW: client,
		Type: dhcpmsg.Request, RequestedAddr: addr, ServerID: serverAddr,
	}
}

func TestServerOffersThenLeasesWhatThePoolSays(t *testing.T) {
	server, _ := testServer(t, corpPool(t))

	offer := server.Handle(discover(hw(1), corpRelay), serverAddr)
	if offer == nil || offer.Type != dhcpmsg.Offer || offer.YourAddr != ip("10.0.10.100") {
		t.Fatalf("offer: %+v", offer)
	}
	if offer.Op != dhcpmsg.OpReply || offer.XID != 77 || !offer.Broadcast || offer.RelayAddr != corpRelay ||
		offer.ClientHW != hw(1) || offer.ServerID != serverAddr {
		t.Fatalf("the offer does not answer the request it was made for: %+v", offer)
	}
	if offer.SubnetMask != ip("255.255.255.0") || !slices.Equal(offer.Routers, []netip.Addr{ip("10.0.10.1")}) ||
		!slices.Equal(offer.DNS, []netip.Addr{ip("10.0.40.10")}) || offer.LeaseSeconds != 3600 {
		t.Fatalf("the offer does not carry the pool's settings: %+v", offer)
	}
	if leases := server.Leases(); len(leases) != 1 || leases[0].State != "offered" || leases[0].MAC != "aa:c1:ab:00:00:01" {
		t.Fatalf("leases after an offer: %+v", leases)
	}

	ack := server.Handle(request(hw(1), corpRelay, offer.YourAddr), serverAddr)
	if ack == nil || ack.Type != dhcpmsg.Ack || ack.YourAddr != ip("10.0.10.100") || ack.LeaseSeconds != 3600 {
		t.Fatalf("ack: %+v", ack)
	}
	if leases := server.Leases(); len(leases) != 1 || leases[0].State != "bound" || leases[0].ExpiresS != 3600 {
		t.Fatalf("leases after the ack: %+v", leases)
	}

	// The same client asking again gets the same address; another client gets the next.
	if again := server.Handle(discover(hw(1), corpRelay), serverAddr); again.YourAddr != ip("10.0.10.100") {
		t.Fatalf("the same client was offered %s the second time", again.YourAddr)
	}
	if other := server.Handle(discover(hw(2), corpRelay), serverAddr); other.YourAddr != ip("10.0.10.101") {
		t.Fatalf("a second client was offered %s", other.YourAddr)
	}
}

func TestServerHonoursAnAddressTheClientAsksForWhenItIsFree(t *testing.T) {
	server, _ := testServer(t, corpPool(t))
	ask := discover(hw(1), corpRelay)
	ask.RequestedAddr = ip("10.0.10.102")
	if offer := server.Handle(ask, serverAddr); offer.YourAddr != ip("10.0.10.102") {
		t.Fatalf("asked for .102, offered %s", offer.YourAddr)
	}
	// Another client asking for the same address, or for one outside the range, gets the
	// lowest free one instead.
	for _, wish := range []string{"10.0.10.102", "10.0.10.7", "192.0.2.1"} {
		ask := discover(hw(2), corpRelay)
		ask.RequestedAddr = ip(wish)
		if offer := server.Handle(ask, serverAddr); offer.YourAddr != ip("10.0.10.100") {
			t.Fatalf("asked for %s, offered %s", wish, offer.YourAddr)
		}
	}
}

func TestServerSaysNothingWhenItHasNothingToOffer(t *testing.T) {
	server, _ := testServer(t, corpPool(t))

	// A relay on a network the server has no pool for.
	if reply := server.Handle(discover(hw(1), ip("10.0.20.1")), serverAddr); reply != nil {
		t.Fatalf("no pool: %+v", reply)
	}
	// A broadcast from the server's own segment: no relay address, no client address.
	if reply := server.Handle(discover(hw(1), netip.Addr{}), serverAddr); reply != nil {
		t.Fatalf("not relayed: %+v", reply)
	}
	// A reply is never answered.
	echo := discover(hw(1), corpRelay)
	echo.Op = dhcpmsg.OpReply
	if reply := server.Handle(echo, serverAddr); reply != nil {
		t.Fatalf("answered a reply: %+v", reply)
	}
	// A full pool.
	for i := byte(1); i <= 3; i++ {
		if offer := server.Handle(discover(hw(i), corpRelay), serverAddr); offer == nil {
			t.Fatalf("client %d got no offer from a pool of three", i)
		}
	}
	if reply := server.Handle(discover(hw(4), corpRelay), serverAddr); reply != nil {
		t.Fatalf("a fourth client was offered %s from a pool of three", reply.YourAddr)
	}
}

func TestServerRefusesAnAddressItCannotGive(t *testing.T) {
	server, _ := testServer(t, corpPool(t))
	server.Handle(request(hw(1), corpRelay, ip("10.0.10.100")), serverAddr)

	for name, addr := range map[string]netip.Addr{
		"held by another client": ip("10.0.10.100"),
		"outside the range":      ip("10.0.10.50"),
		"on another network":     ip("192.168.1.20"),
		"no address at all":      {},
	} {
		nak := server.Handle(request(hw(2), corpRelay, addr), serverAddr)
		if nak == nil || nak.Type != dhcpmsg.Nak || nak.YourAddr.IsValid() || !nak.Broadcast || nak.ServerID != serverAddr {
			t.Errorf("%s: %+v", name, nak)
		}
	}
	if leases := server.Leases(); len(leases) != 1 {
		t.Fatalf("a refused request left a lease behind: %+v", leases)
	}
	// A client that comes back after a restart of the server asks for its old address
	// without a new offer, and gets it if it is free.
	if ack := server.Handle(request(hw(3), corpRelay, ip("10.0.10.102")), serverAddr); ack == nil || ack.Type != dhcpmsg.Ack {
		t.Fatalf("a request for a free address without an offer: %+v", ack)
	}
}

func TestServerWithdrawsAnOfferTheClientDidNotTake(t *testing.T) {
	server, _ := testServer(t, corpPool(t))
	offer := server.Handle(discover(hw(1), corpRelay), serverAddr)

	elsewhere := request(hw(1), corpRelay, ip("10.0.10.200"))
	elsewhere.ServerID = ip("10.0.40.99")
	if reply := server.Handle(elsewhere, serverAddr); reply != nil {
		t.Fatalf("answered a request addressed to another server: %+v", reply)
	}
	if leases := server.Leases(); len(leases) != 0 {
		t.Fatalf("the offer of %s is still held: %+v", offer.YourAddr, leases)
	}
	// A bound lease is not given up because the client also talks to someone else.
	server.Handle(request(hw(1), corpRelay, ip("10.0.10.100")), serverAddr)
	server.Handle(elsewhere, serverAddr)
	if leases := server.Leases(); len(leases) != 1 || leases[0].State != "bound" {
		t.Fatalf("leases: %+v", leases)
	}
}

func TestServerFreesAddressesOnReleaseExpiryAndReset(t *testing.T) {
	server, clock := testServer(t, corpPool(t))
	bind := func(client byte, addr string) {
		t.Helper()
		if ack := server.Handle(request(hw(client), corpRelay, ip(addr)), serverAddr); ack == nil || ack.Type != dhcpmsg.Ack {
			t.Fatalf("client %d could not get %s: %+v", client, addr, ack)
		}
	}
	bind(1, "10.0.10.100")
	bind(2, "10.0.10.101")

	// A release is sent by the client itself, from the address it gives up.
	release := &dhcpmsg.Message{Op: dhcpmsg.OpRequest, ClientAddr: ip("10.0.10.100"), ClientHW: hw(1), Type: dhcpmsg.Release}
	if reply := server.Handle(release, serverAddr); reply != nil {
		t.Fatalf("a release was answered: %+v", reply)
	}
	if leases := server.Leases(); len(leases) != 1 || leases[0].Address != "10.0.10.101" {
		t.Fatalf("after the release: %+v", leases)
	}

	// An offer is held for half a minute, a lease for its lease time.
	server.Handle(discover(hw(3), corpRelay), serverAddr)
	clock.at = clock.at.Add(31 * time.Second)
	if leases := server.Leases(); len(leases) != 1 || leases[0].State != "bound" {
		t.Fatalf("31 seconds after an offer nobody took: %+v", leases)
	}
	clock.at = clock.at.Add(time.Hour)
	if leases := server.Leases(); len(leases) != 0 {
		t.Fatalf("an hour later: %+v", leases)
	}

	bind(1, "10.0.10.100")
	server.Reset()
	if leases := server.Leases(); len(leases) != 0 {
		t.Fatalf("after a reset: %+v", leases)
	}
}

func TestServerDropsLeasesAChangedPoolNoLongerHandsOut(t *testing.T) {
	server, _ := testServer(t, corpPool(t))
	server.Handle(request(hw(1), corpRelay, ip("10.0.10.100")), serverAddr)

	// The range moves: the old lease is gone and the client is offered one from the new range.
	server.Pools().Set(mustPool(t, "10.0.10.0/24", "10.0.10.200-10.0.10.210", "10.0.10.1"))
	if leases := server.Leases(); len(leases) != 0 {
		t.Fatalf("a lease outside the new range survived: %+v", leases)
	}
	if offer := server.Handle(discover(hw(1), corpRelay), serverAddr); offer.YourAddr != ip("10.0.10.200") {
		t.Fatalf("offered %s from a range that starts at .200", offer.YourAddr)
	}
	// The pool goes: nothing is offered and nothing is held.
	if err := server.Pools().Delete("10.0.10.0/24"); err != nil {
		t.Fatal(err)
	}
	if reply := server.Handle(discover(hw(1), corpRelay), serverAddr); reply != nil || len(server.Leases()) != 0 {
		t.Fatalf("after the pool was deleted: %+v, %+v", reply, server.Leases())
	}
}

func listenLoopback(t *testing.T) (*net.UDPConn, netip.AddrPort) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

func exchange(t *testing.T, conn *net.UDPConn, to netip.AddrPort, m *dhcpmsg.Message) *dhcpmsg.Message {
	t.Helper()
	wire, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteToUDPAddrPort(wire, to); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := conn.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("no answer to %s: %v", m.Type, err)
	}
	reply, err := dhcpmsg.Parse(buf[:n])
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestServerAnswersToTheRelayAgentAndNamesItself(t *testing.T) {
	// The test stands where the relay agent would: the server sends its answer to the
	// relay address in the request, on the relay port.
	agent, agentAddr := listenLoopback(t)
	pc, at := listenLoopback(t)
	server := NewDHCPServer(NewPools(mustPool(t, "127.0.0.0/8", "127.0.0.100-127.0.0.110", "127.0.0.1")), quiet)
	server.RelayPort = int(agentAddr.Port())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, pc) }()

	offer := exchange(t, agent, at, discover(hw(1), ip("127.0.0.1")))
	if offer.Type != dhcpmsg.Offer || offer.YourAddr != ip("127.0.0.100") || offer.ServerID != ip("127.0.0.1") {
		t.Fatalf("offer: %+v", offer)
	}
	// Garbage and requests that name no network are passed over without stopping the server.
	agent.WriteToUDPAddrPort([]byte("not dhcp"), at)
	unplaced, _ := discover(hw(2), netip.Addr{}).Marshal()
	agent.WriteToUDPAddrPort(unplaced, at)
	ask := request(hw(1), ip("127.0.0.1"), offer.YourAddr)
	ask.ServerID = offer.ServerID
	if ack := exchange(t, agent, at, ask); ack.Type != dhcpmsg.Ack {
		t.Fatalf("ack: %+v", ack)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

// fakeLinks is a router with a client interface and an uplink.
type fakeLinks map[string]struct {
	index int
	addr  string
}

func (f fakeLinks) name(index int) (string, bool) {
	for name, l := range f {
		if l.index == index {
			return name, true
		}
	}
	return "", false
}

func (f fakeLinks) address(name string) (netip.Addr, bool) {
	l, ok := f[name]
	if !ok || l.addr == "" {
		return netip.Addr{}, false
	}
	return ip(l.addr), true
}

func (f fakeLinks) holder(addr netip.Addr) (string, int, bool) {
	for name, l := range f {
		if l.addr == addr.String() {
			return name, l.index, true
		}
	}
	return "", 0, false
}

func testRelay(t *testing.T) *Relay {
	t.Helper()
	relays, err := NewRelays(map[string]netip.Addr{"eth3.10": serverAddr, "eth3.20": serverAddr})
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelay(relays, quiet)
	relay.links = fakeLinks{
		"eth2":    {index: 2, addr: "10.0.23.1"},
		"eth3.10": {index: 10, addr: "10.0.10.1"},
		"eth3.20": {index: 20, addr: "10.0.20.1"},
		"eth9":    {index: 9},
	}
	return relay
}

func TestRelayForwardsRequestsWithItsAddressOnTheClientNetwork(t *testing.T) {
	relay := testRelay(t)
	wire, _ := discover(hw(1), netip.Addr{}).Marshal()

	next, err := relay.route(wire, 10, ip("10.0.10.10"))
	if err != nil {
		t.Fatal(err)
	}
	if next.to != netip.AddrPortFrom(serverAddr, 67) || next.outIndex != 0 {
		t.Fatalf("a request heard on eth3.10 goes to %+v", next)
	}
	env, _ := dhcpmsg.ReadEnvelope(next.data)
	if env.RelayAddr != ip("10.0.10.1") || env.Hops != 1 {
		t.Fatalf("forwarded request: %+v", env)
	}
	// The guest interface stamps the guest gateway, which is what picks the guest pool.
	next, err = relay.route(wire, 20, ip("0.0.0.0"))
	if env, _ := dhcpmsg.ReadEnvelope(next.data); err != nil || env.RelayAddr != ip("10.0.20.1") {
		t.Fatalf("a request heard on eth3.20: %+v, %v", env, err)
	}
}

func TestRelayHandsRepliesToTheClientSegment(t *testing.T) {
	relay := testRelay(t)
	offer, _ := (&dhcpmsg.Message{
		Op: dhcpmsg.OpReply, XID: 77, Broadcast: true, YourAddr: ip("10.0.20.100"), RelayAddr: ip("10.0.20.1"),
		ClientHW: hw(1), Type: dhcpmsg.Offer, ServerID: serverAddr,
	}).Marshal()

	// A client without an address is answered by broadcast, out the interface that has
	// the relay address, from that address.
	next, err := relay.route(offer, 2, serverAddr)
	if err != nil {
		t.Fatal(err)
	}
	if next.to != netip.AddrPortFrom(ip("255.255.255.255"), 68) || next.outIndex != 20 || next.from != ip("10.0.20.1") {
		t.Fatalf("an offer for the guest network goes to %+v", next)
	}
	if !slices.Equal(next.data, offer) {
		t.Fatal("the reply was changed on its way to the client")
	}

	// A client that already has an address and did not ask for a broadcast gets its
	// answer at that address.
	ack, _ := (&dhcpmsg.Message{
		Op: dhcpmsg.OpReply, ClientAddr: ip("10.0.10.100"), YourAddr: ip("10.0.10.100"), RelayAddr: corpRelay,
		ClientHW: hw(1), Type: dhcpmsg.Ack, ServerID: serverAddr,
	}).Marshal()
	next, err = relay.route(ack, 2, serverAddr)
	if err != nil || next.to != netip.AddrPortFrom(ip("10.0.10.100"), 68) || next.outIndex != 0 {
		t.Fatalf("a renewal's ack goes to %+v, %v", next, err)
	}
}

func TestRelayDropsWhatItHasNoBusinessForwarding(t *testing.T) {
	relay := testRelay(t)
	request, _ := discover(hw(1), netip.Addr{}).Marshal()
	looping, _ := (&dhcpmsg.Message{Op: dhcpmsg.OpRequest, Hops: dhcpmsg.MaxHops, ClientHW: hw(1), Type: dhcpmsg.Discover}).Marshal()
	reply := func(agent netip.Addr) []byte {
		wire, _ := (&dhcpmsg.Message{Op: dhcpmsg.OpReply, Broadcast: true, YourAddr: ip("10.0.10.100"), RelayAddr: agent, ClientHW: hw(1), Type: dhcpmsg.Offer}).Marshal()
		return wire
	}
	if err := relay.relays.Delete("eth3.20"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		data  []byte
		index int
		from  netip.Addr
	}{
		"garbage":                              {[]byte("not dhcp"), 10, ip("10.0.10.10")},
		"request on the uplink":                {request, 2, ip("10.0.23.2")},
		"request on an interface that is gone": {request, 77, ip("10.0.10.10")},
		"request where the relay was removed":  {request, 20, ip("10.0.20.10")},
		"request at the hop limit":             {looping, 10, ip("10.0.10.10")},
		"reply that names no agent":            {reply(netip.Addr{}), 2, serverAddr},
		"reply for another router":             {reply(ip("10.0.99.1")), 2, serverAddr},
		"reply for the removed relay":          {reply(ip("10.0.20.1")), 2, serverAddr},
		"reply for the uplink's address":       {reply(ip("10.0.23.1")), 2, serverAddr},
		"reply from a server nobody asked":     {reply(corpRelay), 10, ip("10.0.10.66")},
	} {
		if next, err := relay.route(c.data, c.index, c.from); err == nil {
			t.Errorf("%s: forwarded to %s", name, next.to)
		}
	}
	// An interface without an address cannot stamp one.
	if err := relay.relays.Set("eth9", serverAddr); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.route(request, 9, ip("0.0.0.0")); err == nil {
		t.Error("relayed from an interface that has no address")
	}
}

func TestRelaysTrackWhatDiffersFromTheirStart(t *testing.T) {
	relays, err := NewRelays(map[string]netip.Addr{"eth3.10": serverAddr, "eth3.20": serverAddr})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(relays.Set("eth3.10", ip("10.0.40.11")))
	must(relays.Delete("eth3.20"))
	must(relays.Set("eth4", serverAddr))
	changed := relays.Changed()
	if len(changed) != 3 || *changed["eth3.10"] != "10.0.40.11" || changed["eth3.20"] != nil || *changed["eth4"] != "10.0.40.10" {
		t.Fatalf("changed: %v", changed)
	}
	must(relays.Set("eth3.10", serverAddr))
	must(relays.Reset("eth3.20"))
	must(relays.Reset("eth4"))
	if changed := relays.Changed(); len(changed) != 0 {
		t.Fatalf("after putting everything back: %v", changed)
	}
	if view := relays.View(); !reflect.DeepEqual(view, map[string]string{"eth3.10": "10.0.40.10", "eth3.20": "10.0.40.10"}) {
		t.Fatalf("view: %v", view)
	}

	for _, bad := range []string{"", "eth3.10", "=10.0.40.10", "eth 3=10.0.40.10", "an-interface-name-too-long=10.0.40.10", "eth1=srv", "eth1=0.0.0.0", "eth1=255.255.255.255", "eth1=224.0.0.1", "eth1=2001:db8::1"} {
		if _, _, err := ParseRelay(bad); err == nil {
			t.Errorf("relay %q was accepted", bad)
		}
	}
	if iface, server, err := ParseRelay("eth3.10=10.0.40.10"); err != nil || iface != "eth3.10" || server != serverAddr {
		t.Fatalf("got %s %s %v", iface, server, err)
	}
	if relays.Set("eth/1", serverAddr) == nil || relays.Delete("") == nil || relays.Reset("a b") == nil {
		t.Error("a relay was changed by something that is not an interface name")
	}
}

func TestRelayAndServerRenewALeaseOverLoopback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the relay agent's socket options are Linux only")
	}
	// Three sockets on loopback: the client's, the relay agent's and the server's. The
	// client already has its address, so every answer can be sent to it directly; the
	// broadcast towards a client without one needs a real segment and is tested in the lab.
	pc, serverAt := listenLoopback(t)
	agentAt := netip.MustParseAddrPort(freePort(t))
	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 100)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	server := NewDHCPServer(NewPools(mustPool(t, "127.0.0.0/8", "127.0.0.100-127.0.0.110", "127.0.0.1", "127.0.0.53")), quiet)
	server.RelayPort = int(agentAt.Port())
	relays, err := NewRelays(map[string]netip.Addr{"lo": ip("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelay(relays, quiet)
	relay.ServerPort = int(serverAt.Port())
	relay.ClientPort = int(client.LocalAddr().(*net.UDPAddr).AddrPort().Port())

	manager := NewManager(quiet, RelayService(agentAt.String(), relay))
	if err := manager.StartAll(); err != nil {
		t.Fatal(err)
	}
	defer manager.StopAll()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go server.Serve(ctx, pc)

	renew := &dhcpmsg.Message{Op: dhcpmsg.OpRequest, XID: 5, ClientAddr: ip("127.0.0.100"), ClientHW: hw(1), Type: dhcpmsg.Request}
	ack := exchange(t, client, agentAt, renew)
	if ack.Type != dhcpmsg.Ack || ack.YourAddr != ip("127.0.0.100") || ack.XID != 5 {
		t.Fatalf("ack: %+v", ack)
	}
	// The answer came through the agent: it carries the agent's address on the client's
	// network, which the client never wrote.
	if ack.RelayAddr != ip("127.0.0.1") || ack.ServerID != ip("127.0.0.1") || !slices.Equal(ack.DNS, []netip.Addr{ip("127.0.0.53")}) {
		t.Fatalf("ack: %+v", ack)
	}
	if leases := server.Leases(); len(leases) != 1 || leases[0].Address != "127.0.0.100" {
		t.Fatalf("leases: %+v", leases)
	}

	// With the relay removed from the interface the same request goes nowhere.
	if err := relays.Delete("lo"); err != nil {
		t.Fatal(err)
	}
	wire, _ := renew.Marshal()
	client.WriteToUDPAddrPort(wire, agentAt)
	client.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _, err := client.ReadFromUDPAddrPort(make([]byte, 2048)); err == nil {
		t.Fatalf("got %d bytes back through an interface that no longer relays", n)
	}
}

func TestControlChangesPoolsAndRelaysAndReportsWhatChanged(t *testing.T) {
	dhcp := NewDHCPServer(NewPools(corpPool(t)), quiet)
	relays, err := NewRelays(map[string]netip.Addr{"eth3.10": serverAddr})
	if err != nil {
		t.Fatal(err)
	}
	c := &Controller{Services: NewManager(quiet), Zone: NewStore(Zone{}), DHCP: dhcp, Relays: relays}

	state := c.Handle(Request{Cmd: "status"}).State
	if state.Changed != nil || state.Pools["10.0.10.0/24"].Router != "10.0.10.1" || state.Relays["eth3.10"] != "10.0.40.10" {
		t.Fatalf("status: %+v", state)
	}

	wrong := PoolSpec{Range: "10.0.10.100-10.0.10.102", Router: "10.0.10.254", DNS: []string{"10.0.40.10"}}
	reply := c.Handle(Request{Cmd: "pool.set", Name: "10.0.10.0/24", Pool: &wrong})
	if !reply.OK || reply.State.Changed == nil || reply.State.Changed.Pools["10.0.10.0/24"].Router != "10.0.10.254" {
		t.Fatalf("pool.set: %+v", reply)
	}
	reply = c.Handle(Request{Cmd: "relay.set", Name: "eth3.10", Addrs: []string{"10.0.40.11"}})
	if !reply.OK || *reply.State.Changed.Relays["eth3.10"] != "10.0.40.11" {
		t.Fatalf("relay.set: %+v", reply)
	}
	reply = c.Handle(Request{Cmd: "relay.del", Name: "eth3.10"})
	if server, listed := reply.State.Changed.Relays["eth3.10"]; !reply.OK || !listed || server != nil || len(reply.State.Relays) != 0 {
		t.Fatalf("relay.del: %+v", reply)
	}
	reply = c.Handle(Request{Cmd: "pool.del", Name: "10.0.10.0/24"})
	if pool, listed := reply.State.Changed.Pools["10.0.10.0/24"]; !reply.OK || !listed || pool != nil {
		t.Fatalf("pool.del: %+v", reply)
	}
	text, _ := json.Marshal(reply.State)
	if want := `"changed":{"pools":{"10.0.10.0/24":null},"relays":{"eth3.10":null}}`; !strings.Contains(string(text), want) {
		t.Fatalf("state as JSON: %s", text)
	}

	// One name at a time, then everything.
	if reply = c.Handle(Request{Cmd: "pool.reset", Name: "10.0.10.0/24"}); !reply.OK || len(reply.State.Changed.Pools) != 0 {
		t.Fatalf("pool.reset: %+v", reply)
	}
	if reply = c.Handle(Request{Cmd: "relay.reset", Name: "eth3.10"}); !reply.OK || reply.State.Changed != nil {
		t.Fatalf("relay.reset: %+v", reply)
	}
	dhcp.Handle(request(hw(1), corpRelay, ip("10.0.10.100")), serverAddr)
	if leases := c.State().Leases; len(leases) != 1 || leases[0].Address != "10.0.10.100" {
		t.Fatalf("leases in the state: %+v", leases)
	}
	c.Handle(Request{Cmd: "relay.del", Name: "eth3.10"})
	if reply = c.Handle(Request{Cmd: "reset"}); !reply.OK || reply.State.Changed != nil || len(reply.State.Leases) != 0 {
		t.Fatalf("reset: %+v", reply)
	}

	for name, req := range map[string]Request{
		"pool.set without a pool":    {Cmd: "pool.set", Name: "10.0.10.0/24"},
		"pool.set with a bad range":  {Cmd: "pool.set", Name: "10.0.10.0/24", Pool: &PoolSpec{Range: "10.0.11.1-10.0.11.9", Router: "10.0.10.1"}},
		"pool.del of a non-subnet":   {Cmd: "pool.del", Name: "corp"},
		"relay.set without a server": {Cmd: "relay.set", Name: "eth3.10"},
		"relay.set with two servers": {Cmd: "relay.set", Name: "eth3.10", Addrs: []string{"10.0.40.10", "10.0.40.11"}},
		"relay.set with a name":      {Cmd: "relay.set", Name: "eth3.10", Addrs: []string{"srv"}},
		"relay.del of no interface":  {Cmd: "relay.del"},
	} {
		if reply := c.Handle(req); reply.OK || reply.Error == "" {
			t.Errorf("%s: %+v", name, reply)
		}
	}

	// A server without pools or relays says so instead of pretending.
	plain := &Controller{Services: NewManager(quiet), Zone: NewStore(Zone{})}
	if reply := plain.Handle(Request{Cmd: "pool.del", Name: "10.0.10.0/24"}); reply.OK || !strings.Contains(reply.Error, "leases no addresses") {
		t.Fatalf("pool command on a server without pools: %+v", reply)
	}
	if reply := plain.Handle(Request{Cmd: "relay.del", Name: "eth1"}); reply.OK || !strings.Contains(reply.Error, "relays nothing") {
		t.Fatalf("relay command on a server without relays: %+v", reply)
	}
	if state := plain.Handle(Request{Cmd: "status"}).State; state.Pools != nil || state.Relays != nil || state.Leases != nil {
		t.Fatalf("status of a server without pools or relays: %+v", state)
	}
}
