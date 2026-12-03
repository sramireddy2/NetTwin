package probe

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dhcpmsg"
	"github.com/sramireddy2/NetTwin/lab/netkit/internal/svc"
)

var (
	testRelay  = netip.MustParseAddr("10.0.10.1")
	testServer = netip.MustParseAddr("10.0.40.10")
	patient    = DHCPOptions{Timeout: time.Second, Tries: 2}
	hurried    = DHCPOptions{Timeout: 40 * time.Millisecond, Tries: 3}
)

// leaseServer answers on a loopback port the way the twin's DHCP server does from behind
// a relay agent. The test plays the agent: it stamps the relay address into each request,
// lets the real server decide, and hands the answer back to the client. tamper may change
// or drop (by returning nil) an answer on its way.
func leaseServer(t *testing.T, tamper func(*dhcpmsg.Message) *dhcpmsg.Message) (netip.AddrPort, *svc.DHCPServer) {
	t.Helper()
	pool, err := svc.NewPool("10.0.10.0/24", svc.PoolSpec{
		Range: "10.0.10.100-10.0.10.101", Router: "10.0.10.1", DNS: []string{"10.0.40.10", "10.0.40.11"},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := svc.NewDHCPServer(svc.NewPools(pool), slog.New(slog.NewTextHandler(io.Discard, nil)))
	pc, port := listenUDP(t)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req, err := dhcpmsg.Parse(buf[:n])
			if err != nil {
				continue
			}
			req.RelayAddr = testRelay
			reply := server.Handle(req, testServer)
			if reply != nil && tamper != nil {
				reply = tamper(reply)
			}
			if reply == nil {
				continue
			}
			if wire, err := reply.Marshal(); err == nil {
				pc.WriteTo(wire, from)
			}
		}
	}()
	return netip.AddrPortFrom(loopback, uint16(port)), server
}

func clientSocket(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func mac(last byte) dhcpmsg.HWAddr { return dhcpmsg.HWAddr{0xaa, 0xc1, 0xab, 0, 0, last} }

func TestLeaseGoesThroughTheWholeExchangeAndReportsWhatItWasGiven(t *testing.T) {
	at, server := leaseServer(t, nil)
	res, err := lease(context.Background(), clientSocket(t), mac(1), at, patient)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Acked || res.Error != "" || res.MAC != "aa:c1:ab:00:00:01" {
		t.Fatalf("result: %+v", res)
	}
	if res.Address != "10.0.10.100" || res.Netmask != "255.255.255.0" || res.Subnet != "10.0.10.0/24" ||
		res.Router != "10.0.10.1" || !slices.Equal(res.Nameservers, []string{"10.0.40.10", "10.0.40.11"}) ||
		res.LeaseS != 3600 || res.Server != "10.0.40.10" || res.Relay != "10.0.10.1" || res.RTTMS <= 0 {
		t.Fatalf("result: %+v", res)
	}
	// The exchange ended in a lease on the server, not just an offer.
	if leases := server.Leases(); len(leases) != 1 || leases[0].State != "bound" || leases[0].MAC != res.MAC {
		t.Fatalf("leases on the server: %+v", leases)
	}

	// The same client again gets the same address, the next client the next, and a third
	// finds the pool of two empty.
	again, _ := lease(context.Background(), clientSocket(t), mac(1), at, patient)
	second, _ := lease(context.Background(), clientSocket(t), mac(2), at, patient)
	if again.Address != "10.0.10.100" || second.Address != "10.0.10.101" || !second.Acked {
		t.Fatalf("again %+v, second %+v", again, second)
	}
	third, err := lease(context.Background(), clientSocket(t), mac(3), at, hurried)
	if err != nil || third.Acked || third.Error != "no_offer" || third.Address != "" {
		t.Fatalf("third client: %+v, %v", third, err)
	}
}

func TestLeaseReportsSilenceAsNoOffer(t *testing.T) {
	_, port := listenUDP(t) // bound and never read: every DISCOVER is swallowed
	start := time.Now()
	res, err := lease(context.Background(), clientSocket(t), mac(1), netip.AddrPortFrom(loopback, uint16(port)), hurried)
	if err != nil || res.Acked || res.Error != "no_offer" {
		t.Fatalf("result: %+v, %v", res, err)
	}
	if waited := time.Since(start); waited < 3*hurried.Timeout {
		t.Fatalf("gave up after %s, before three tries of %s", waited, hurried.Timeout)
	}
}

func TestLeaseTellsARefusalFromAConfirmationThatNeverCame(t *testing.T) {
	// A server that offers and then refuses.
	at, _ := leaseServer(t, func(m *dhcpmsg.Message) *dhcpmsg.Message {
		if m.Type == dhcpmsg.Ack {
			return &dhcpmsg.Message{Op: dhcpmsg.OpReply, XID: m.XID, ClientHW: m.ClientHW, Type: dhcpmsg.Nak, ServerID: m.ServerID}
		}
		return m
	})
	res, err := lease(context.Background(), clientSocket(t), mac(1), at, patient)
	if err != nil || res.Acked || res.Error != "nak" {
		t.Fatalf("refused: %+v, %v", res, err)
	}

	// A server that offers and then goes quiet. What was offered is still reported.
	at, _ = leaseServer(t, func(m *dhcpmsg.Message) *dhcpmsg.Message {
		if m.Type == dhcpmsg.Ack {
			return nil
		}
		return m
	})
	res, err = lease(context.Background(), clientSocket(t), mac(1), at, hurried)
	if err != nil || res.Acked || res.Error != "no_ack" || res.Address != "10.0.10.100" || res.Router != "10.0.10.1" {
		t.Fatalf("no confirmation: %+v, %v", res, err)
	}
}

func TestLeaseIgnoresAnswersMeantForSomeoneElse(t *testing.T) {
	// Every answer is preceded by one for another transaction and one for another client,
	// both offering an address the real server never would.
	conn, port := listenUDP(t)
	at, _ := leaseServer(t, nil)
	real, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(at))
	if err != nil {
		t.Fatal(err)
	}
	defer real.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			req, err := dhcpmsg.Parse(buf[:n])
			if err != nil {
				continue
			}
			for _, wrong := range []*dhcpmsg.Message{
				{Op: dhcpmsg.OpReply, XID: req.XID + 1, ClientHW: req.ClientHW, Type: dhcpmsg.Offer, YourAddr: netip.MustParseAddr("192.0.2.66")},
				{Op: dhcpmsg.OpReply, XID: req.XID, ClientHW: mac(99), Type: dhcpmsg.Offer, YourAddr: netip.MustParseAddr("192.0.2.66")},
				{Op: dhcpmsg.OpRequest, XID: req.XID, ClientHW: req.ClientHW, Type: dhcpmsg.Discover},
			} {
				wire, _ := wrong.Marshal()
				conn.WriteTo(wire, from)
			}
			conn.WriteTo([]byte("not dhcp"), from)
			// Then the real answer, fetched from the real server.
			real.Write(buf[:n])
			real.SetReadDeadline(time.Now().Add(time.Second))
			answer := make([]byte, 2048)
			if m, err := real.Read(answer); err == nil {
				conn.WriteTo(answer[:m], from)
			}
		}
	}()
	res, err := lease(context.Background(), clientSocket(t), mac(1), netip.AddrPortFrom(loopback, uint16(port)), patient)
	if err != nil || !res.Acked || res.Address != "10.0.10.100" {
		t.Fatalf("result: %+v, %v", res, err)
	}
}

func TestLeaseStopsWhenItsContextEnds(t *testing.T) {
	_, port := listenUDP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := lease(ctx, clientSocket(t), mac(1), netip.AddrPortFrom(loopback, uint16(port)), DHCPOptions{Timeout: 5 * time.Second, Tries: 5})
	if err != nil || res.Acked || res.Error != "no_offer" {
		t.Fatalf("result: %+v, %v", res, err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("kept waiting %s after its context ended", waited)
	}
}

func TestLeaseRejectsWhatCannotWork(t *testing.T) {
	for name, opt := range map[string]DHCPOptions{
		"no interface":      {Iface: "nettwin-none0", Timeout: time.Second, Tries: 1},
		"no tries":          {Iface: "lo", Timeout: time.Second},
		"six tries":         {Iface: "lo", Timeout: time.Second, Tries: 6},
		"no wait":           {Iface: "lo", Tries: 1},
		"loopback has none": {Iface: "lo", Timeout: time.Second, Tries: 1},
	} {
		if res, err := Lease(context.Background(), opt); err == nil {
			t.Errorf("%s: ran and returned %+v", name, res)
		}
	}
}
