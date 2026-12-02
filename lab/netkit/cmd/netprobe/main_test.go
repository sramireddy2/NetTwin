package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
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
	} {
		code, out, errOut := runProbe(t, args...)
		if code != exitUsage || out != "" || errOut == "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
}
