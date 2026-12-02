package svc

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dnsmsg"
)

func testZone(t *testing.T) Zone {
	t.Helper()
	zone, err := ParseZone([]string{
		"srv.nettwin.test=10.0.40.10",
		"Files.NetTwin.Test.=10.0.40.10",
		"files.nettwin.test=10.0.40.11",
	})
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

func TestParseZoneNormalisesNamesAndRejectsBadRecords(t *testing.T) {
	zone := testZone(t)
	if len(zone) != 2 || len(zone["files.nettwin.test"]) != 2 {
		t.Fatalf("zone: %v", zone)
	}
	for _, bad := range []string{"srv.nettwin.test", "=10.0.0.1", "srv=not-an-ip", "srv=2001:db8::1"} {
		if _, err := ParseZone([]string{bad}); err == nil {
			t.Errorf("record %q was accepted", bad)
		}
	}
}

func ask(t *testing.T, zone Zone, name string, qtype uint16) dnsmsg.Response {
	t.Helper()
	query, err := dnsmsg.BuildQuery(77, name, qtype)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := dnsmsg.ParseResponse(zone.Answer(query))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.ID != 77 || !resp.Header.Authoritative {
		t.Fatalf("header: %+v", resp.Header)
	}
	return resp
}

func TestZoneAnswers(t *testing.T) {
	zone := testZone(t)

	known := ask(t, zone, "FILES.nettwin.test", dnsmsg.TypeA)
	if known.Header.Rcode != dnsmsg.RcodeNoError || len(known.Addrs) != 2 {
		t.Fatalf("known name: %+v", known)
	}
	if known.Addrs[0] != netip.MustParseAddr("10.0.40.10") {
		t.Fatalf("addresses: %v", known.Addrs)
	}

	if missing := ask(t, zone, "nope.nettwin.test", dnsmsg.TypeA); missing.Header.Rcode != dnsmsg.RcodeNXDomain {
		t.Fatalf("unknown name: %+v", missing)
	}

	// A name that exists but has no record of the type asked for is not an error.
	const typeAAAA = 28
	nodata := ask(t, zone, "srv.nettwin.test", typeAAAA)
	if nodata.Header.Rcode != dnsmsg.RcodeNoError || len(nodata.Addrs) != 0 {
		t.Fatalf("no data: %+v", nodata)
	}
}

func TestZoneDropsOrRejectsWhatItCannotAnswer(t *testing.T) {
	zone := testZone(t)
	query, _ := dnsmsg.BuildQuery(5, "srv.nettwin.test", dnsmsg.TypeA)

	if zone.Answer(query[:7]) != nil {
		t.Error("a datagram too short to carry an id must be dropped")
	}
	if zone.Answer(zone.Answer(query)) != nil {
		t.Error("a response must never be answered")
	}

	rcode := func(msg []byte) uint8 {
		t.Helper()
		resp, err := dnsmsg.ParseResponse(zone.Answer(msg))
		if err != nil {
			t.Fatal(err)
		}
		if resp.Header.ID != 5 {
			t.Fatalf("the reply must carry the id of the query, got %d", resp.Header.ID)
		}
		return resp.Header.Rcode
	}
	if got := rcode(query[:len(query)-3]); got != dnsmsg.RcodeFormErr {
		t.Errorf("truncated question: rcode %d", got)
	}
	status := bytes.Clone(query)
	status[2] |= 2 << 3 // opcode 2, a server status request
	if got := rcode(status); got != dnsmsg.RcodeNotImp {
		t.Errorf("unsupported opcode: rcode %d", got)
	}
	chaos := bytes.Clone(query)
	chaos[len(chaos)-1] = 3 // class CH
	if got := rcode(chaos); got != dnsmsg.RcodeRefused {
		t.Errorf("class other than IN: rcode %d", got)
	}
}

func TestDatagramServiceStopsWhenTheContextEnds(t *testing.T) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeUDPEcho(ctx, pc) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a cancelled service must stop cleanly, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the service did not stop")
	}
}

func TestTCPEchoServesUpToItsLimitAndRefusesTheRest(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeTCPEcho(ctx, ln, 1, time.Second) }()

	first, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	first.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := first.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(first, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("echo: %q, %v", buf, err)
	}

	// The only slot is taken: a second client is accepted by the kernel and closed at once.
	second, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	second.SetDeadline(time.Now().Add(2 * time.Second))
	if n, err := second.Read(buf); n != 0 || err == nil {
		t.Fatalf("second connection: read %d bytes, err %v", n, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the echo service did not stop with a connection open")
	}
}

func TestTCPEchoClosesIdleConnections(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ServeTCPEcho(ctx, ln, 4, 50*time.Millisecond)

	conn, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("an idle connection should be closed by the server, got %v", err)
	}
}

func TestHTTPEndpoint(t *testing.T) {
	server := httptest.NewServer(NewHTTPServer("srv").Handler)
	defer server.Close()
	for path, want := range map[string]int{
		"/":        http.StatusOK,
		"/healthz": http.StatusOK,
		"/secret":  http.StatusNotFound,
	} {
		resp, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
		}
		if path == "/" && string(body) != "srv file server\n" {
			t.Errorf("GET / body %q", body)
		}
	}
	resp, err := http.Post(server.URL+"/", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST / = %d, want 405", resp.StatusCode)
	}
}
