// netsvc runs the services of the twin's file server in one process: a web endpoint, TCP
// and UDP echo, and an authoritative DNS responder for the lab's own names.
//
//	netsvc -a srv.nettwin.test=10.0.40.10 -a files.nettwin.test=10.0.40.10
//
// An empty listen address leaves that service out. It runs until it gets SIGINT or
// SIGTERM, then stops accepting and lets requests in flight finish.
//
// While it runs, the same binary controls it over a Unix socket:
//
//	netsvc ctl status
//	netsvc ctl stop|start dns|http|echo
//	netsvc ctl record set NAME ADDRESS [ADDRESS ...]
//	netsvc ctl record del|reset NAME
//	netsvc ctl reset
//
// Every ctl command prints the state of the server afterwards as one line of JSON, with
// what differs from the way it was started under "changed".
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/svc"
)

const defaultSocket = "/run/netsvc.sock"

// records collects repeated -a flags.
type records []string

func (r *records) String() string     { return fmt.Sprint(*r) }
func (r *records) Set(v string) error { *r = append(*r, v); return nil }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "ctl" {
		os.Exit(runCtl(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	var zoneRecords records
	httpAddr := flag.String("http", ":80", "listen address of the web endpoint")
	echoAddr := flag.String("echo", ":7", "listen address of the TCP and UDP echo services")
	dnsAddr := flag.String("dns", ":53", "listen address of the DNS responder (UDP)")
	socket := flag.String("ctl", defaultSocket, "path of the control socket")
	flag.Var(&zoneRecords, "a", "an address record, name=IPv4 address (repeatable)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	zone, err := svc.ParseZone(zoneRecords)
	if err != nil {
		log.Error("bad zone", "err", err)
		os.Exit(2)
	}
	store := svc.NewStore(zone)
	hostname, _ := os.Hostname()
	var services []svc.Service
	if *httpAddr != "" {
		services = append(services, svc.HTTPService(*httpAddr, hostname))
	}
	if *echoAddr != "" {
		services = append(services, svc.EchoService(*echoAddr))
	}
	if *dnsAddr != "" {
		services = append(services, svc.DNSService(*dnsAddr, store, log))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, log, svc.NewManager(log, services...), store, *socket); err != nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}

// serve starts every service before it reports anything as running, so a port that is
// already taken fails the start instead of leaving half a server, then answers control
// requests until ctx ends.
func serve(ctx context.Context, log *slog.Logger, services *svc.Manager, store *svc.Store, socket string) error {
	ln, err := svc.ListenControl(socket)
	if err != nil {
		return err
	}
	defer os.Remove(socket)
	defer services.StopAll()
	if err := services.StartAll(); err != nil {
		ln.Close()
		return err
	}
	log.Info("serving", "services", services.States(), "names", len(store.Records()), "control", socket)
	return svc.ServeControl(ctx, ln, &svc.Controller{Services: services, Zone: store}, log)
}

const ctlUsage = `usage: netsvc ctl [-s SOCKET] COMMAND
  status                              the services, the records and what has been changed
  start|stop SERVICE                  bring one service up or down
  record set NAME ADDRESS [ADDRESS..] give a name these addresses
  record del NAME                     remove a name
  record reset NAME                   put a name back the way the server was started
  reset                               put everything back the way the server was started`

// runCtl sends one command to a running server. It prints the state after the command on
// stdout and exits 0, or prints why not on stderr and exits 1 (2 for a command that makes
// no sense).
func runCtl(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("netsvc ctl", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, ctlUsage) }
	socket := fs.String("s", defaultSocket, "path of the control socket")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	req, err := ctlRequest(fs.Args())
	if err != nil {
		fmt.Fprintln(stderr, "netsvc ctl:", err)
		fmt.Fprintln(stderr, ctlUsage)
		return 2
	}
	reply, err := svc.Call(ctx, *socket, req)
	if err != nil {
		fmt.Fprintln(stderr, "netsvc ctl:", err)
		return 1
	}
	if !reply.OK {
		fmt.Fprintln(stderr, "netsvc ctl:", reply.Error)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(reply.State); err != nil {
		fmt.Fprintln(stderr, "netsvc ctl:", err)
		return 1
	}
	return 0
}

// ctlRequest turns the words of a ctl command into a request.
func ctlRequest(args []string) (svc.Request, error) {
	bad := errors.New("not a command")
	if len(args) == 0 {
		return svc.Request{}, bad
	}
	switch cmd, rest := args[0], args[1:]; {
	case (cmd == "status" || cmd == "reset") && len(rest) == 0:
		return svc.Request{Cmd: cmd}, nil
	case (cmd == "start" || cmd == "stop") && len(rest) == 1:
		return svc.Request{Cmd: cmd, Name: rest[0]}, nil
	case cmd == "record" && len(rest) >= 3 && rest[0] == "set":
		return svc.Request{Cmd: "record.set", Name: rest[1], Addrs: rest[2:]}, nil
	case cmd == "record" && len(rest) == 2 && (rest[0] == "del" || rest[0] == "reset"):
		return svc.Request{Cmd: "record." + rest[0], Name: rest[1]}, nil
	}
	return svc.Request{}, bad
}
