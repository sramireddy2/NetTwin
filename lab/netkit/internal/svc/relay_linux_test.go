//go:build linux

package svc

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

// The broadcast towards a client goes out with a hand-built control message that names
// the interface and the source address. A layout the kernel does not like makes sendmsg
// fail, and a wrong interface index sends the datagram nowhere, so sending one datagram
// over loopback this way and reading it back checks both.
func TestSendingOutANamedInterfaceWithASourceAddress(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no loopback interface named lo")
	}
	sender, err := listenRelay("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	receiver, at := listenLoopback(t)

	if err := writeVia(sender, []byte("offer"), at, lo.Index, netip.MustParseAddr("127.0.0.7")); err != nil {
		t.Fatalf("the kernel refused the control message: %v", err)
	}
	buf := make([]byte, 16)
	receiver.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, from, err := receiver.ReadFromUDPAddrPort(buf)
	if err != nil || string(buf[:n]) != "offer" {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
	if from.Addr() != netip.MustParseAddr("127.0.0.7") {
		t.Fatalf("the datagram left from %s, not from the address it was told to use", from.Addr())
	}

	// And the other direction: a datagram that arrives is reported with its interface.
	if _, err := receiver.WriteToUDPAddrPort([]byte("discover"), sender.LocalAddr().(*net.UDPAddr).AddrPort()); err != nil {
		t.Fatal(err)
	}
	sender.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, index, _, err := readWithInterface(sender, buf, make([]byte, 256))
	if err != nil || string(buf[:n]) != "discover" || index != lo.Index {
		t.Fatalf("read %q on interface %d (lo is %d), %v", buf[:n], index, lo.Index, err)
	}
}
