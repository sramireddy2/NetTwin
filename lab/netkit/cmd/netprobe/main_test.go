package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func runProbe(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestTCPProbePrintsOneJSONLineAndExitsByOutcome(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	code, out, _ := runProbe(t, "tcp", "-W", "1", "127.0.0.1", port)
	var open struct {
		Target string
		Port   int
		Open   bool
	}
	if err := json.Unmarshal([]byte(out), &open); err != nil {
		t.Fatalf("output is not JSON: %q", out)
	}
	if code != exitAnswered || !open.Open || open.Target != "127.0.0.1" || strings.Count(out, "\n") != 1 {
		t.Fatalf("open port: exit %d, output %q", code, out)
	}

	ln.Close()
	code, out, _ = runProbe(t, "tcp", "127.0.0.1", port)
	if code != exitSilent || !strings.Contains(out, `"error":"refused"`) {
		t.Fatalf("closed port: exit %d, output %q", code, out)
	}
}

func TestUsageErrorsExitTwoAndPrintNothingOnStdout(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"smtp", "10.0.0.1"},
		{"icmp"},
		{"icmp", "srv.nettwin.test"},
		{"icmp", "-c", "0", "127.0.0.1"},
		{"icmp", "--bogus", "127.0.0.1"},
		{"tcp", "127.0.0.1"},
		{"tcp", "127.0.0.1", "99999"},
		{"udp", "127.0.0.1", "seven"},
		{"dns", "127.0.0.1"},
		{"dns", "-n", "9", "127.0.0.1", "srv.nettwin.test"},
		{"resolve"},
		{"resolve", "a.test", "b.test"},
		{"resolve", "-n", "0", "srv.nettwin.test"},
		{"resolve", "-f", "/no/such/resolv.conf", "srv.nettwin.test"},
		{"dhcp"},
		{"dhcp", "eth1", "eth2"},
		{"dhcp", "-n", "9", "lo"},
		{"dhcp", "nettwin-none0"},
		{"dhcp", "lo"},
	} {
		code, out, errOut := runProbe(t, args...)
		if code != exitUsage || out != "" || errOut == "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
}

func TestResolveReadsTheResolverConfigurationItIsGiven(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(conf, []byte("# no nameserver configured\nsearch nettwin.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runProbe(t, "resolve", "-f", conf, "files.nettwin.test")
	want := `{"name":"files.nettwin.test","nameservers":[],"error":"no_nameservers"}`
	if code != exitSilent || out != want+"\n" {
		t.Fatalf("exit %d, output %q", code, out)
	}
}
