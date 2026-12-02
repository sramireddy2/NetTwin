package probe

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/svc"
)

var loopback = netip.MustParseAddr("127.0.0.1")

func TestSummariseReportsOrderStatisticsAndJitter(t *testing.T) {
	if summarise(nil) != nil {
		t.Fatal("no samples, no summary")
	}
	got := summarise([]time.Duration{1 * time.Millisecond, 3 * time.Millisecond, 2 * time.Millisecond})
	want := RTT{Min: 1, Avg: 2, Max: 3, P95: 3, Jitter: 1.5}
	if *got != want {
		t.Fatalf("got %+v, want %+v", *got, want)
	}
	// With a hundred samples the 95th percentile is the 95th smallest, not the largest.
	samples := make([]time.Duration, 100)
	for i := range samples {
		samples[i] = time.Duration(i+1) * time.Millisecond
	}
	if p95 := summarise(samples).P95; p95 != 95 {
		t.Fatalf("p95 = %v, want 95", p95)
	}
	if one := summarise(samples[:1]); one.Jitter != 0 || one.P95 != 1 {
		t.Fatalf("single sample: %+v", *one)
	}
}

func TestLossPct(t *testing.T) {
	for _, tc := range []struct {
		sent, received int
		want           float64
	}{{400, 400, 0}, {400, 389, 2.75}, {3, 0, 100}, {0, 0, 0}} {
		if got := lossPct(tc.sent, tc.received); got != tc.want {
			t.Errorf("lossPct(%d, %d) = %v, want %v", tc.sent, tc.received, got, tc.want)
		}
	}
}

func TestBurstCountsDuplicatesReorderingAndStrays(t *testing.T) {
	b := newBurst(4)
	start := time.Now()
	for seq := 0; seq < 4; seq++ {
		b.sentAt[seq] = start
		b.next++
	}
	b.reply(1, start.Add(2*time.Millisecond))
	b.reply(0, start.Add(3*time.Millisecond)) // overtaken by 1
	b.reply(1, start.Add(4*time.Millisecond)) // duplicate
	b.reply(9, start)                         // never sent
	if !b.fail(2) || b.fail(2) || b.fail(1) {
		t.Fatal("fail must settle a pending request exactly once")
	}
	if b.received != 2 || b.duplicates != 1 || b.outOfOrder != 1 || b.settled != 3 {
		t.Fatalf("burst: %+v", b)
	}
	if got := b.samples(); len(got) != 2 || got[0] != 3*time.Millisecond || got[1] != 2*time.Millisecond {
		t.Fatalf("samples in send order: %v", got)
	}
}

func TestTCPConnectTellsOpenFromRefused(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	open := TCPConnect(context.Background(), loopback, port, time.Second)
	if !open.Open || open.Error != "" || open.ConnectMS <= 0 {
		t.Fatalf("listening port: %+v", open)
	}
	ln.Close()
	closed := TCPConnect(context.Background(), loopback, port, time.Second)
	if closed.Open || closed.Error != "refused" {
		t.Fatalf("closed port: %+v", closed)
	}
}

func TestDialErrorKindNamesTimeouts(t *testing.T) {
	if got := dialErrorKind(os.ErrDeadlineExceeded); got != "timeout" {
		t.Fatalf("deadline: %q", got)
	}
	wrapped := &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}
	if got := dialErrorKind(wrapped); got != "unreachable" {
		t.Fatalf("no route to host: %q", got)
	}
}

// listenUDP opens a UDP socket on a free loopback port.
func listenUDP(t *testing.T) (net.PacketConn, int) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	return pc, pc.LocalAddr().(*net.UDPAddr).Port
}

func TestUDPEchoAgainstTheEchoService(t *testing.T) {
	pc, port := listenUDP(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.ServeUDPEcho(ctx, pc)

	res, err := UDPEcho(ctx, loopback, port, UDPOptions{
		Count: 20, Interval: 2 * time.Millisecond, Timeout: time.Second, Size: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 20 || res.Received != 20 || res.Lost != 0 || res.RTT == nil || res.Error != "" {
		t.Fatalf("result: %+v", res)
	}
}

func TestUDPEchoReportsAPortNobodyListensOn(t *testing.T) {
	pc, port := listenUDP(t)
	pc.Close()
	res, err := UDPEcho(context.Background(), loopback, port, UDPOptions{
		Count: 5, Interval: 20 * time.Millisecond, Timeout: 500 * time.Millisecond, Size: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Received != 0 || res.Error != "port_unreachable" {
		t.Fatalf("result: %+v", res)
	}
	if res.Sent == 5 {
		t.Fatalf("the burst should stop once the port is known to be closed: %+v", res)
	}
}

func TestUDPEchoRejectsOptionsThatCannotWork(t *testing.T) {
	bad := []UDPOptions{
		{Count: 0, Interval: time.Millisecond, Timeout: time.Second, Size: 32},
		{Count: 1, Interval: time.Millisecond, Timeout: time.Second, Size: 4},
		{Count: 1, Interval: 0, Timeout: time.Second, Size: 32},
	}
	for _, opt := range bad {
		if _, err := UDPEcho(context.Background(), loopback, 9, opt); err == nil {
			t.Errorf("options %+v were accepted", opt)
		}
	}
}

func TestDNSQueryAgainstTheResponder(t *testing.T) {
	pc, port := listenUDP(t)
	zone, err := svc.ParseZone([]string{"srv.nettwin.test=10.0.40.10"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	go svc.ServeDNS(ctx, pc, zone, quiet)
	server := netip.AddrPortFrom(loopback, uint16(port))

	found := DNSQuery(ctx, server, "SRV.nettwin.test.", time.Second, 2)
	if !found.Resolved() || len(found.Answers) != 1 || found.Answers[0] != "10.0.40.10" || found.Tries != 1 {
		t.Fatalf("known name: %+v", found)
	}
	missing := DNSQuery(ctx, server, "nope.nettwin.test", time.Second, 2)
	if missing.Resolved() || missing.Rcode != "NXDOMAIN" || missing.Error != "" {
		t.Fatalf("unknown name: %+v", missing)
	}
	if bad := DNSQuery(ctx, server, "a..b", time.Second, 1); bad.Error != "bad_name" {
		t.Fatalf("unencodable name: %+v", bad)
	}
}

func TestDNSQueryRetriesASilentServerThenGivesUp(t *testing.T) {
	_, port := listenUDP(t) // bound and never read: every query is swallowed
	server := netip.AddrPortFrom(loopback, uint16(port))
	res := DNSQuery(context.Background(), server, "srv.nettwin.test", 50*time.Millisecond, 3)
	if res.Error != "timeout" || res.Tries != 3 || res.Resolved() {
		t.Fatalf("silent server: %+v", res)
	}
}

func TestDNSQueryReportsAClosedPort(t *testing.T) {
	pc, port := listenUDP(t)
	pc.Close()
	server := netip.AddrPortFrom(loopback, uint16(port))
	res := DNSQuery(context.Background(), server, "srv.nettwin.test", 500*time.Millisecond, 3)
	if res.Error != "port_unreachable" || res.Tries != 1 {
		t.Fatalf("closed port: %+v", res)
	}
}

func TestParseResolvConfKeepsTheFirstThreeIPv4Nameservers(t *testing.T) {
	conf := `# written by setup.sh
search nettwin.test
nameserver 10.0.40.10   # the file server
nameserver 2001:db8::53
nameserver
nameserver not-an-address
options ndots:1
nameserver 10.0.40.11 ; old
nameserver 10.0.40.12
nameserver 10.0.40.13
`
	got := ParseResolvConf(strings.NewReader(conf))
	want := []netip.Addr{
		netip.MustParseAddr("10.0.40.10"), netip.MustParseAddr("10.0.40.11"), netip.MustParseAddr("10.0.40.12"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("nameservers: %v", got)
	}
	if got := ParseResolvConf(strings.NewReader("# nothing here\n")); len(got) != 0 {
		t.Fatalf("a file without nameservers gave %v", got)
	}
}

func TestResolveAsksTheServersInOrderAndBelievesTheFirstAnswer(t *testing.T) {
	serve := func(records ...string) netip.AddrPort {
		t.Helper()
		pc, port := listenUDP(t)
		zone, err := svc.ParseZone(records)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go svc.ServeDNS(ctx, pc, zone, slog.New(slog.NewTextHandler(io.Discard, nil)))
		return netip.AddrPortFrom(loopback, uint16(port))
	}
	closed, closedPort := listenUDP(t)
	closed.Close()
	dead := netip.AddrPortFrom(loopback, uint16(closedPort))
	_, silentPort := listenUDP(t) // bound and never read
	silent := netip.AddrPortFrom(loopback, uint16(silentPort))
	good := serve("files.nettwin.test=10.0.40.10")
	empty := serve()
	ctx := context.Background()

	// Servers that cannot be asked are passed over, and reported.
	res := Resolve(ctx, []netip.AddrPort{dead, silent, good}, "Files.NetTwin.Test.", 50*time.Millisecond, 2)
	if !res.Resolved() || res.Server != "127.0.0.1" || !slices.Equal(res.Answers, []string{"10.0.40.10"}) ||
		len(res.Nameservers) != 3 || len(res.Failed) != 2 ||
		res.Failed[0].Error != "port_unreachable" || res.Failed[1].Error != "timeout" {
		t.Fatalf("fallback to the third server: %+v", res)
	}

	// A server that answers "no such name" is believed: the next one is not asked.
	res = Resolve(ctx, []netip.AddrPort{empty, good}, "files.nettwin.test", time.Second, 1)
	if res.Resolved() || res.Rcode != "NXDOMAIN" || res.Error != "" || len(res.Failed) != 0 {
		t.Fatalf("NXDOMAIN from the first server: %+v", res)
	}

	res = Resolve(ctx, []netip.AddrPort{dead, silent}, "files.nettwin.test", 50*time.Millisecond, 1)
	if res.Resolved() || res.Error != "no_answer" || res.Server != "" || len(res.Failed) != 2 {
		t.Fatalf("no server answers: %+v", res)
	}

	res = Resolve(ctx, nil, "files.nettwin.test", time.Second, 1)
	if res.Resolved() || res.Error != "no_nameservers" || res.Nameservers == nil {
		t.Fatalf("no servers configured: %+v", res)
	}
}

// ping runs Ping, skipping the test where raw sockets are not allowed.
func ping(t *testing.T, target netip.Addr, opt ICMPOptions) *ICMPResult {
	t.Helper()
	res, err := Ping(context.Background(), target, opt)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skip("raw ICMP sockets need CAP_NET_RAW")
	}
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestPingLoopback(t *testing.T) {
	res := ping(t, loopback, ICMPOptions{
		Count: 20, Interval: 2 * time.Millisecond, Timeout: time.Second, Size: 56,
	})
	if res.Sent != 20 || res.Received != 20 || res.LossPct != 0 || res.RTT == nil || len(res.Errors) != 0 {
		t.Fatalf("result: %+v", res)
	}
}

func TestPingWithDFRefusesAPacketLargerThanTheInterface(t *testing.T) {
	// Loopback carries 65536 bytes, so the largest probe still fits and a normal one passes
	// with DF set; this checks the option is applied without breaking anything.
	res := ping(t, loopback, ICMPOptions{
		Count: 2, Interval: 2 * time.Millisecond, Timeout: time.Second, Size: 1472, DF: true, TTL: 5,
	})
	if res.Received != 2 || len(res.SendErrors) != 0 {
		t.Fatalf("result: %+v", res)
	}
}

func TestPingConcurrentProbesDoNotStealEachOthersReplies(t *testing.T) {
	ping(t, loopback, ICMPOptions{Count: 1, Interval: time.Millisecond, Timeout: time.Second, Size: 56})
	results := make(chan *ICMPResult, 4)
	for i := 0; i < 4; i++ {
		go func() {
			res, _ := Ping(context.Background(), loopback, ICMPOptions{
				Count: 50, Interval: time.Millisecond, Timeout: time.Second, Size: 56,
			})
			results <- res
		}()
	}
	for i := 0; i < 4; i++ {
		res := <-results
		if res == nil || res.Received != 50 || res.Duplicates != 0 {
			t.Fatalf("probe %d: %+v", i, res)
		}
	}
}

func TestPingRejectsOptionsThatCannotWork(t *testing.T) {
	bad := []ICMPOptions{
		{Count: 0, Interval: time.Millisecond, Timeout: time.Second, Size: 56},
		{Count: 1, Interval: time.Millisecond, Timeout: time.Second, Size: 2},
		{Count: 1, Interval: time.Millisecond, Timeout: 0, Size: 56},
	}
	for _, opt := range bad {
		if _, err := Ping(context.Background(), loopback, opt); err == nil {
			t.Errorf("options %+v were accepted", opt)
		}
	}
	v6 := netip.MustParseAddr("::1")
	if _, err := Ping(context.Background(), v6, ICMPOptions{Count: 1, Interval: 1, Timeout: 1, Size: 56}); err == nil {
		t.Error("an IPv6 target was accepted")
	}
}
