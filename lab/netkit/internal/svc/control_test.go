package svc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dnsmsg"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, len(list))
	for i, a := range list {
		out[i] = netip.MustParseAddr(a)
	}
	return out
}

func TestStoreTracksWhatDiffersFromItsStart(t *testing.T) {
	base, err := ParseZone([]string{"srv.nettwin.test=10.0.40.10", "files.nettwin.test=10.0.40.10"})
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(base)
	if changed := store.Changed(); len(changed) != 0 {
		t.Fatalf("a fresh store has changes: %v", changed)
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.Set("Files.NetTwin.Test.", addrs("10.0.40.11")))
	must(store.Delete("srv.nettwin.test"))
	must(store.Set("new.nettwin.test", addrs("10.0.40.20", "10.0.40.12")))
	changed := store.Changed()
	if len(changed) != 3 ||
		!slices.Equal(changed["files.nettwin.test"], []string{"10.0.40.11"}) ||
		len(changed["srv.nettwin.test"]) != 0 ||
		!slices.Equal(changed["new.nettwin.test"], []string{"10.0.40.12", "10.0.40.20"}) {
		t.Fatalf("changed: %v", changed)
	}
	if got := ask(t, base, "files.nettwin.test", dnsmsg.TypeA); got.Addrs[0] != netip.MustParseAddr("10.0.40.10") {
		t.Fatalf("the zone the store was started from was modified: %v", got.Addrs)
	}

	// Setting a name to what it started with, in any order, is not a change.
	must(store.Set("files.nettwin.test", addrs("10.0.40.10")))
	must(store.Reset("srv.nettwin.test"))
	must(store.Reset("new.nettwin.test"))
	if changed := store.Changed(); len(changed) != 0 {
		t.Fatalf("after putting everything back: %v", changed)
	}
	must(store.Delete("files.nettwin.test"))
	store.ResetAll()
	if records := store.Records(); len(records) != 2 || len(store.Changed()) != 0 {
		t.Fatalf("after ResetAll: %v", records)
	}
}

func TestStoreAnswersFromTheRecordsAsTheyAreNow(t *testing.T) {
	store := NewStore(testZone(t))
	rcode := func() uint8 {
		t.Helper()
		query, _ := dnsmsg.BuildQuery(9, "srv.nettwin.test", dnsmsg.TypeA)
		resp, err := dnsmsg.ParseResponse(store.Answer(query))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Header.Rcode
	}
	if rcode() != dnsmsg.RcodeNoError {
		t.Fatal("the name should resolve at the start")
	}
	store.Delete("srv.nettwin.test")
	if rcode() != dnsmsg.RcodeNXDomain {
		t.Fatal("a deleted name should not resolve")
	}
}

func TestStoreRejectsWhatCannotBeARecord(t *testing.T) {
	store := NewStore(Zone{})
	tooMany := make([]netip.Addr, maxAddrs+1)
	for i := range tooMany {
		tooMany[i] = netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 1)})
	}
	for name, list := range map[string][]netip.Addr{
		"":                                addrs("10.0.0.1"),
		"a..b":                            addrs("10.0.0.1"),
		"bad name.test":                   addrs("10.0.0.1"),
		"semi;colon.test":                 addrs("10.0.0.1"),
		"none.test":                       nil,
		"v6.test":                         addrs("2001:db8::1"),
		"twice.test":                      addrs("10.0.0.1", "10.0.0.1"),
		"many.test":                       tooMany,
		strings.Repeat("a", 64) + ".test": addrs("10.0.0.1"),
	} {
		if err := store.Set(name, list); err == nil {
			t.Errorf("Set(%q, %v) was accepted", name, list)
		}
	}
	if len(store.Records()) != 0 {
		t.Fatalf("a rejected record was stored: %v", store.Records())
	}
}

// freePort returns a loopback port that was free a moment ago.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// dnsRcode asks the responder at addr for srv.nettwin.test over a connected UDP socket,
// which is how a client learns that nothing listens: the kernel turns the ICMP "port
// unreachable" into a refused read.
func dnsRcode(t *testing.T, addr string) (uint8, error) {
	t.Helper()
	conn, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	query, _ := dnsmsg.BuildQuery(3, "srv.nettwin.test", dnsmsg.TypeA)
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write(query); err != nil {
		return 0, err
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		return 0, err
	}
	resp, err := dnsmsg.ParseResponse(buf[:n])
	if err != nil {
		t.Fatal(err)
	}
	return resp.Header.Rcode, nil
}

func TestManagerStopsAndStartsServicesOnTheSamePorts(t *testing.T) {
	dnsAddr, httpAddr := freePort(t), freePort(t)
	m := NewManager(quiet,
		DNSService(dnsAddr, NewStore(testZone(t)), quiet),
		HTTPService(httpAddr, "srv"),
	)
	defer m.StopAll()
	if got := m.Stopped(); !slices.Equal(got, []string{"dns", "http"}) {
		t.Fatalf("before any start: %v", got)
	}
	if err := m.StartAll(); err != nil {
		t.Fatal(err)
	}
	// No connection is kept between requests, so each one meets the server as it is now.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	get := func() error {
		resp, err := client.Get("http://" + httpAddr + "/healthz")
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	for round := range 2 {
		if rcode, err := dnsRcode(t, dnsAddr); err != nil || rcode != dnsmsg.RcodeNoError {
			t.Fatalf("round %d, dns up: rcode %d, err %v", round, rcode, err)
		}
		if err := get(); err != nil {
			t.Fatalf("round %d, http up: %v", round, err)
		}
		if err := m.Stop("dns"); err != nil {
			t.Fatal(err)
		}
		if err := m.Stop("http"); err != nil {
			t.Fatal(err)
		}
		if _, err := dnsRcode(t, dnsAddr); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("round %d, dns down: want a refused read, got %v", round, err)
		}
		if err := get(); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("round %d, http down: want a refused connection, got %v", round, err)
		}
		if got := m.States(); got["dns"] != "stopped" || got["http"] != "stopped" {
			t.Fatalf("round %d, states: %v", round, got)
		}
		// Stopping what is stopped and starting what runs are both fine.
		if err := errors.Join(m.Stop("dns"), m.Start("dns"), m.Start("dns"), m.Start("http")); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Start("smtp"); err == nil {
		t.Error("an unknown service was started")
	}
	if err := m.Stop("smtp"); err == nil {
		t.Error("an unknown service was stopped")
	}
}

func TestManagerReportsAPortItCannotBind(t *testing.T) {
	taken, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	m := NewManager(quiet, DNSService(taken.LocalAddr().String(), Zone{}, quiet))
	if err := m.Start("dns"); err == nil {
		t.Fatal("a service started on a port that is in use")
	}
	if got := m.States()["dns"]; got != "stopped" {
		t.Fatalf("state after a failed start: %s", got)
	}
}

// startControl runs a controller with a DNS service on a control socket in a temporary
// directory and returns the socket path and the DNS address.
func startControl(t *testing.T) (socket, dnsAddr string) {
	t.Helper()
	dnsAddr = freePort(t)
	store := NewStore(testZone(t))
	m := NewManager(quiet, DNSService(dnsAddr, store, quiet))
	if err := m.StartAll(); err != nil {
		t.Fatal(err)
	}
	socket = filepath.Join(t.TempDir(), "ctl.sock")
	ln, err := ListenControl(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeControl(ctx, ln, &Controller{Services: m, Zone: store}, quiet) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("control server: %v", err)
		}
		m.StopAll()
	})
	return socket, dnsAddr
}

func call(t *testing.T, socket string, req Request) Reply {
	t.Helper()
	reply, err := Call(context.Background(), socket, req)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestControlChangesTheServerAndReportsWhatChanged(t *testing.T) {
	socket, dnsAddr := startControl(t)

	status := call(t, socket, Request{Cmd: "status"})
	if !status.OK || status.State.Changed != nil || status.State.Services["dns"] != "running" ||
		len(status.State.Records) != 2 {
		t.Fatalf("status at the start: %+v", status.State)
	}

	stopped := call(t, socket, Request{Cmd: "stop", Name: "dns"})
	if !stopped.OK || !slices.Equal(stopped.State.Changed.Stopped, []string{"dns"}) {
		t.Fatalf("after stop: %+v", stopped)
	}
	if _, err := dnsRcode(t, dnsAddr); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("the responder still answers after stop: %v", err)
	}

	set := call(t, socket, Request{Cmd: "record.set", Name: "srv.nettwin.test", Addrs: []string{"10.0.40.99"}})
	if !set.OK || !slices.Equal(set.State.Changed.Records["srv.nettwin.test"], []string{"10.0.40.99"}) {
		t.Fatalf("after record.set: %+v", set)
	}
	del := call(t, socket, Request{Cmd: "record.del", Name: "files.nettwin.test"})
	if list, ok := del.State.Changed.Records["files.nettwin.test"]; !del.OK || !ok || len(list) != 0 {
		t.Fatalf("after record.del: %+v", del.State.Changed)
	}
	one := call(t, socket, Request{Cmd: "record.reset", Name: "files.nettwin.test"})
	if _, still := one.State.Changed.Records["files.nettwin.test"]; !one.OK || still {
		t.Fatalf("after record.reset: %+v", one.State.Changed)
	}

	reset := call(t, socket, Request{Cmd: "reset"})
	if !reset.OK || reset.State.Changed != nil || reset.State.Services["dns"] != "running" {
		t.Fatalf("after reset: %+v", reset.State)
	}
	if rcode, err := dnsRcode(t, dnsAddr); err != nil || rcode != dnsmsg.RcodeNoError {
		t.Fatalf("the responder after reset: rcode %d, err %v", rcode, err)
	}
}

func TestControlRefusesWhatItCannotDo(t *testing.T) {
	socket, _ := startControl(t)
	for _, req := range []Request{
		{Cmd: "restart", Name: "dns"},
		{Cmd: "stop", Name: "smtp"},
		{Cmd: "start"},
		{Cmd: "record.set", Name: "srv.nettwin.test"},
		{Cmd: "record.set", Name: "srv.nettwin.test", Addrs: []string{"ten.zero.forty.ten"}},
		{Cmd: "record.set", Name: "bad name", Addrs: []string{"10.0.40.10"}},
		{Cmd: "record.del"},
	} {
		if reply := call(t, socket, req); reply.OK || reply.Error == "" || reply.State != nil {
			t.Errorf("%+v was not refused: %+v", req, reply)
		}
	}
	if status := call(t, socket, Request{Cmd: "status"}); status.State.Changed != nil {
		t.Fatalf("a refused command changed the server: %+v", status.State.Changed)
	}

	// Anything that is not one line of JSON gets an error reply, not silence.
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintln(conn, "stop dns")
	raw, _ := io.ReadAll(conn)
	if want := `{"ok":false,"error":"a request is one line of JSON"}`; string(raw) != want+"\n" {
		t.Fatalf("reply to a malformed request: %q", raw)
	}
}

func TestListenControlReplacesAStaleSocketAndRefusesALiveOne(t *testing.T) {
	socket, _ := startControl(t)
	if _, err := ListenControl(socket); err == nil {
		t.Fatal("a second server took over a socket that is in use")
	}

	stale := filepath.Join(t.TempDir(), "stale.sock")
	old, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	old.Close() // the file stays behind, as it does when a server is killed
	ln, err := ListenControl(stale)
	if err != nil {
		t.Fatalf("a stale socket file was not replaced: %v", err)
	}
	defer ln.Close()
	if info, err := os.Stat(stale); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket permissions: %v, %v", info, err)
	}

	if _, err := Call(context.Background(), filepath.Join(t.TempDir(), "none.sock"), Request{Cmd: "status"}); err == nil {
		t.Fatal("a call to a socket nobody listens on succeeded")
	}
}
