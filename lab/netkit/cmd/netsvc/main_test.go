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
	} {
		if _, err := ctlRequest(strings.Fields(words)); err == nil {
			t.Errorf("%q was accepted", words)
		}
	}
}

// startServer runs serve with a DNS responder on a free loopback port and returns the
// control socket once the server answers on it.
func startServer(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()
	zone, err := svc.ParseZone([]string{"srv.nettwin.test=10.0.40.10"})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := svc.NewStore(zone)
	socket := filepath.Join(t.TempDir(), "ctl.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, log, svc.NewManager(log, svc.DNSService(addr, store, log)), store, socket)
	}()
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
