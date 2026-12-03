package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/svc"
)

func TestCtlRequestReadsEveryCommand(t *testing.T) {
	good := map[string]svc.Request{
		"status":                      {Cmd: "status"},
		"reset":                       {Cmd: "reset"},
		"stop dns":                    {Cmd: "stop", Name: "dns"},
		"start http":                  {Cmd: "start", Name: "http"},
		"record set a.test 10.0.0.1":  {Cmd: "record.set", Name: "a.test", Addrs: []string{"10.0.0.1"}},
		"record set a.test 10.1 10.2": {Cmd: "record.set", Name: "a.test", Addrs: []string{"10.1", "10.2"}},
		"record del a.test":           {Cmd: "record.del", Name: "a.test"},
		"record reset a.test":         {Cmd: "record.reset", Name: "a.test"},
		"pool set 10.0.10.0/24 range=10.0.10.100-10.0.10.199 router=10.0.10.1 dns=10.0.40.10,10.0.40.11 lease=600": {
			Cmd: "pool.set", Name: "10.0.10.0/24",
			Pool: &svc.PoolSpec{Range: "10.0.10.100-10.0.10.199", Router: "10.0.10.1", DNS: []string{"10.0.40.10", "10.0.40.11"}, LeaseS: 600},
		},
		"pool set 10.0.20.0/24 router=10.0.20.1 range=10.0.20.100-10.0.20.199": {
			Cmd: "pool.set", Name: "10.0.20.0/24",
			Pool: &svc.PoolSpec{Range: "10.0.20.100-10.0.20.199", Router: "10.0.20.1", DNS: []string{}},
		},
		"pool del 10.0.10.0/24":        {Cmd: "pool.del", Name: "10.0.10.0/24"},
		"pool reset 10.0.10.0/24":      {Cmd: "pool.reset", Name: "10.0.10.0/24"},
		"relay set eth3.10 10.0.40.10": {Cmd: "relay.set", Name: "eth3.10", Addrs: []string{"10.0.40.10"}},
		"relay del eth3.10":            {Cmd: "relay.del", Name: "eth3.10"},
		"relay reset eth3.10":          {Cmd: "relay.reset", Name: "eth3.10"},
	}
	for words, want := range good {
		got, err := ctlRequest(strings.Fields(words))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %+v, %v", words, got, err)
		}
	}
	for _, words := range []string{
		"", "restart dns", "status now", "stop", "stop dns http", "record", "record set a.test",
		"record del", "record del a.test b.test", "record add a.test 10.0.0.1",
		"pool", "pool set 10.0.10.0/24", "pool set 10.0.10.0/24 colour=blue",
		"pool set 10.0.10.0/24 range=a range=b", "pool del", "pool add 10.0.10.0/24 router=10.0.10.1",
		"relay", "relay set eth3.10", "relay set eth3.10 10.0.40.10 10.0.40.11", "relay del",
	} {
		if _, err := ctlRequest(strings.Fields(words)); err == nil {
			t.Errorf("%q was accepted", words)
		}
	}
}

func freeUDPAddr(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	return pc.LocalAddr().String()
}

// startServer runs serve with a DNS responder on a free loopback port, plus whatever
// more adds to the configuration, and returns the control socket once the server answers
// on it.
func startServer(t *testing.T, more ...func(*config)) string {
	t.Helper()
	c := config{dnsAddr: freeUDPAddr(t), records: []string{"srv.nettwin.test=10.0.40.10"}}
	for _, add := range more {
		add(&c)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	control, services, err := build(c, log)
	if err != nil {
		t.Fatal(err)
	}
	control.Services = svc.NewManager(log, services...)
	socket := filepath.Join(t.TempDir(), "ctl.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, log, control, socket) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	for range 200 {
		if _, err := svc.Call(ctx, socket, svc.Request{Cmd: "status"}); err == nil {
			return socket
		}
		select {
		case err := <-done:
			t.Fatalf("serve stopped before it answered: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("the server never answered on its control socket")
	return ""
}

func ctl(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runCtl(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestCtlPrintsTheStateAfterEachCommand(t *testing.T) {
	socket := startServer(t)

	code, out, _ := ctl(t, "-s", socket, "status")
	want := `{"services":{"dns":"running"},"records":{"srv.nettwin.test":["10.0.40.10"]}}`
	if code != 0 || out != want+"\n" {
		t.Fatalf("status: exit %d, output %q", code, out)
	}

	code, out, _ = ctl(t, "-s", socket, "stop", "dns")
	var state svc.State
	if err := json.Unmarshal([]byte(out), &state); err != nil || code != 0 {
		t.Fatalf("stop: exit %d, output %q", code, out)
	}
	if state.Services["dns"] != "stopped" || state.Changed == nil || len(state.Changed.Stopped) != 1 {
		t.Fatalf("state after stop: %+v", state)
	}

	code, out, _ = ctl(t, "-s", socket, "record", "set", "files.nettwin.test", "10.0.40.11", "10.0.40.10")
	want = `"changed":{"stopped":["dns"],"records":{"files.nettwin.test":["10.0.40.10","10.0.40.11"]}}`
	if code != 0 || !strings.Contains(out, want) {
		t.Fatalf("record set: exit %d, output %q", code, out)
	}

	code, out, _ = ctl(t, "-s", socket, "reset")
	if code != 0 || strings.Contains(out, "changed") || !strings.Contains(out, `"dns":"running"`) {
		t.Fatalf("reset: exit %d, output %q", code, out)
	}
}

func TestCtlExitsByWhatWentWrong(t *testing.T) {
	socket := startServer(t)
	// A command the server refuses: exit 1, the reason on stderr, nothing on stdout.
	code, out, errOut := ctl(t, "-s", socket, "stop", "smtp")
	if code != 1 || out != "" || !strings.Contains(errOut, `no service "smtp"`) {
		t.Fatalf("refused command: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	// No server to ask: exit 1.
	code, out, errOut = ctl(t, "-s", filepath.Join(t.TempDir(), "none.sock"), "status")
	if code != 1 || out != "" || !strings.Contains(errOut, "no server answers") {
		t.Fatalf("no server: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	// Words that are not a command: exit 2 and the usage, without asking the server.
	for _, args := range [][]string{{}, {"restart", "dns"}, {"-x", "status"}} {
		code, out, errOut = ctl(t, append([]string{"-s", socket}, args...)...)
		if code != 2 || out != "" || !strings.Contains(errOut, "usage: netsvc ctl") {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
}

const corpPoolFlag = "10.0.10.0/24 range=10.0.10.100-10.0.10.199 router=10.0.10.1 dns=10.0.40.10"

func TestCtlChangesAPoolAndPutsItBack(t *testing.T) {
	socket := startServer(t, func(c *config) {
		c.dhcpAddr, c.pools = freeUDPAddr(t), []string{corpPoolFlag}
	})
	corp := `"10.0.10.0/24":{"range":"10.0.10.100-10.0.10.199","router":"10.0.10.1","dns":["10.0.40.10"],"lease_s":3600}`

	code, out, _ := ctl(t, "-s", socket, "status")
	if code != 0 || !strings.Contains(out, `"dhcp":"running"`) || !strings.Contains(out, `"pools":{`+corp+`}`) || strings.Contains(out, "changed") {
		t.Fatalf("status: exit %d, output %q", code, out)
	}

	code, out, _ = ctl(t, "-s", socket, "pool", "set", "10.0.10.0/24", "range=10.0.10.100-10.0.10.199", "router=10.0.10.254", "dns=10.0.40.10")
	want := `"changed":{"pools":{"10.0.10.0/24":{"range":"10.0.10.100-10.0.10.199","router":"10.0.10.254","dns":["10.0.40.10"],"lease_s":3600}}}`
	if code != 0 || !strings.Contains(out, want) {
		t.Fatalf("pool set: exit %d, output %q", code, out)
	}
	code, out, _ = ctl(t, "-s", socket, "pool", "del", "10.0.10.0/24")
	if code != 0 || !strings.Contains(out, `"changed":{"pools":{"10.0.10.0/24":null}}`) {
		t.Fatalf("pool del: exit %d, output %q", code, out)
	}
	// Writing the pool the way it was started is the same as never having touched it.
	code, out, _ = ctl(t, append([]string{"-s", socket, "pool", "set"}, strings.Fields(corpPoolFlag)...)...)
	if code != 0 || strings.Contains(out, "changed") || !strings.Contains(out, corp) {
		t.Fatalf("pool set back: exit %d, output %q", code, out)
	}

	// The server refuses a pool that cannot be right, and has no relays to change.
	code, _, errOut := ctl(t, "-s", socket, "pool", "set", "10.0.10.0/24", "range=10.0.11.1-10.0.11.9", "router=10.0.10.1")
	if code != 1 || !strings.Contains(errOut, "not inside the subnet") {
		t.Fatalf("bad range: exit %d, stderr %q", code, errOut)
	}
	code, _, errOut = ctl(t, "-s", socket, "relay", "del", "eth3.10")
	if code != 1 || !strings.Contains(errOut, "relays nothing") {
		t.Fatalf("relay command on a DHCP server: exit %d, stderr %q", code, errOut)
	}
	// Words that are not a pool never reach the server.
	code, _, errOut = ctl(t, "-s", socket, "pool", "set", "10.0.10.0/24", "colour=blue")
	if code != 2 || !strings.Contains(errOut, "bad pool setting") {
		t.Fatalf("bad words: exit %d, stderr %q", code, errOut)
	}
}

func TestCtlChangesARelayAndPutsItBack(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the relay agent's socket options are Linux only")
	}
	socket := startServer(t, func(c *config) {
		c.dhcpAddr, c.relays = freeUDPAddr(t), []string{"eth3.10=10.0.40.10", "eth3.20=10.0.40.10"}
	})
	code, out, _ := ctl(t, "-s", socket, "status")
	if code != 0 || !strings.Contains(out, `"relay":"running"`) ||
		!strings.Contains(out, `"relays":{"eth3.10":"10.0.40.10","eth3.20":"10.0.40.10"}`) || strings.Contains(out, "changed") {
		t.Fatalf("status: exit %d, output %q", code, out)
	}
	code, out, _ = ctl(t, "-s", socket, "relay", "set", "eth3.20", "10.0.40.11")
	if code != 0 || !strings.Contains(out, `"changed":{"relays":{"eth3.20":"10.0.40.11"}}`) {
		t.Fatalf("relay set: exit %d, output %q", code, out)
	}
	code, out, _ = ctl(t, "-s", socket, "relay", "del", "eth3.10")
	if code != 0 || !strings.Contains(out, `"changed":{"relays":{"eth3.10":null,"eth3.20":"10.0.40.11"}}`) {
		t.Fatalf("relay del: exit %d, output %q", code, out)
	}
	code, out, _ = ctl(t, "-s", socket, "stop", "relay")
	if code != 0 || !strings.Contains(out, `"relay":"stopped"`) || !strings.Contains(out, `"stopped":["relay"]`) {
		t.Fatalf("stop relay: exit %d, output %q", code, out)
	}
	code, out, _ = ctl(t, "-s", socket, "reset")
	if code != 0 || strings.Contains(out, "changed") || !strings.Contains(out, `"relay":"running"`) {
		t.Fatalf("reset: exit %d, output %q", code, out)
	}
	code, _, errOut := ctl(t, "-s", socket, "pool", "del", "10.0.10.0/24")
	if code != 1 || !strings.Contains(errOut, "leases no addresses") {
		t.Fatalf("pool command on a relay agent: exit %d, stderr %q", code, errOut)
	}
}

func TestBuildRefusesAConfigurationThatCannotRun(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, c := range map[string]config{
		"a server that is also a relay": {pools: []string{corpPoolFlag}, relays: []string{"eth1=10.0.40.10"}},
		"a pool without a range":        {pools: []string{"10.0.10.0/24 router=10.0.10.1"}},
		"a pool with a stray word":      {pools: []string{corpPoolFlag + " extra"}},
		"an empty pool":                 {pools: []string{"  "}},
		"a relay without a server":      {relays: []string{"eth1"}},
		"a record without an address":   {records: []string{"srv.nettwin.test"}},
	} {
		if _, _, err := build(c, log); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// With nothing asked for, nothing runs, and the control channel still has a zone.
	control, services, err := build(config{}, log)
	if err != nil || len(services) != 0 || control.Zone == nil || control.DHCP != nil || control.Relays != nil {
		t.Fatalf("empty configuration: %+v, %d services, %v", control, len(services), err)
	}
}
