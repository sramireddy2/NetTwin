// netsvc runs the twin's small network services in one process. On the file server that
// is a web endpoint, TCP and UDP echo, an authoritative DNS responder for the lab's own
// names and a DHCP server:
//
//	netsvc -a srv.nettwin.test=10.0.40.10 -a files.nettwin.test=10.0.40.10 \
//	    -pool "10.0.10.0/24 range=10.0.10.100-10.0.10.199 router=10.0.10.1 dns=10.0.40.10"
//
// On the router that is the gateway of the client networks it is a DHCP relay agent:
//
//	netsvc -http "" -echo "" -dns "" -relay eth3.10=10.0.40.10 -relay eth3.20=10.0.40.10
//
// An empty listen address leaves that service out; the DHCP server runs when a pool is
// given and the relay agent when a relay is. It runs until it gets SIGINT or SIGTERM,
// then stops accepting and lets requests in flight finish.
//
// While it runs, the same binary controls it over a Unix socket:
//
//	netsvc ctl status
//	netsvc ctl stop|start dns|http|echo|dhcp|relay
//	netsvc ctl record set NAME ADDRESS [ADDRESS ...]
//	netsvc ctl record del|reset NAME
//	netsvc ctl pool set SUBNET range=FIRST-LAST router=ADDRESS [dns=ADDRESS[,ADDRESS]] [lease=SECONDS]
//	netsvc ctl pool del|reset SUBNET
//	netsvc ctl relay set INTERFACE SERVER
//	netsvc ctl relay del|reset INTERFACE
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
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/svc"
)

const defaultSocket = "/run/netsvc.sock"

// list collects a flag that may be given more than once.
type list []string

func (l *list) String() string     { return fmt.Sprint(*l) }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "ctl" {
		os.Exit(runCtl(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	var zoneRecords, poolFlags, relayFlags list
	httpAddr := flag.String("http", ":80", "listen address of the web endpoint")
	echoAddr := flag.String("echo", ":7", "listen address of the TCP and UDP echo services")
	dnsAddr := flag.String("dns", ":53", "listen address of the DNS responder (UDP)")
	dhcpAddr := flag.String("dhcp", ":67", "listen address of the DHCP server or relay agent (UDP)")
	socket := flag.String("ctl", defaultSocket, "path of the control socket")
	flag.Var(&zoneRecords, "a", "an address record, name=IPv4 address (repeatable)")
	flag.Var(&poolFlags, "pool", "a DHCP pool: SUBNET range=FIRST-LAST router=ADDRESS [dns=ADDRESS,..] [lease=SECONDS] (repeatable)")
	flag.Var(&relayFlags, "relay", "an interface to relay DHCP for, INTERFACE=SERVER (repeatable)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	control, services, err := build(config{
		httpAddr: *httpAddr, echoAddr: *echoAddr, dnsAddr: *dnsAddr, dhcpAddr: *dhcpAddr,
		records: zoneRecords, pools: poolFlags, relays: relayFlags,
	}, log)
	if err != nil {
		log.Error("bad configuration", "err", err)
		os.Exit(2)
	}
	control.Services = svc.NewManager(log, services...)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, log, control, *socket); err != nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}

// config is what the command line says to run.
type config struct {
	httpAddr, echoAddr, dnsAddr, dhcpAddr string
	records, pools, relays                []string
}

// build turns the configuration into the services to run and the state the control
// channel changes. Nothing is opened yet.
func build(c config, log *slog.Logger) (*svc.Controller, []svc.Service, error) {
	zone, err := svc.ParseZone(c.records)
	if err != nil {
		return nil, nil, err
	}
	control := &svc.Controller{Zone: svc.NewStore(zone)}
	hostname, _ := os.Hostname()
	var services []svc.Service
	if c.httpAddr != "" {
		services = append(services, svc.HTTPService(c.httpAddr, hostname))
	}
	if c.echoAddr != "" {
		services = append(services, svc.EchoService(c.echoAddr))
	}
	if c.dnsAddr != "" {
		services = append(services, svc.DNSService(c.dnsAddr, control.Zone, log))
	}
	if len(c.pools) > 0 && len(c.relays) > 0 {
		return nil, nil, errors.New("a node is a DHCP server or a relay agent, not both: they listen on the same port")
	}
	if len(c.pools) > 0 {
		pools, err := parsePools(c.pools)
		if err != nil {
			return nil, nil, err
		}
		control.DHCP = svc.NewDHCPServer(svc.NewPools(pools...), log)
		services = append(services, svc.DHCPService(c.dhcpAddr, control.DHCP))
	}
	if len(c.relays) > 0 {
		if control.Relays, err = parseRelays(c.relays); err != nil {
			return nil, nil, err
		}
		services = append(services, svc.RelayService(c.dhcpAddr, svc.NewRelay(control.Relays, log)))
	}
	return control, services, nil
}

// parsePools reads the -pool flags, each a subnet followed by the pool's settings.
func parsePools(flags []string) ([]svc.Pool, error) {
	var pools []svc.Pool
	for _, text := range flags {
		words := strings.Fields(text)
		if len(words) == 0 {
			return nil, errors.New("an empty pool")
		}
		spec, err := svc.ParsePoolWords(words[1:])
		if err != nil {
			return nil, err
		}
		pool, err := svc.NewPool(words[0], spec)
		if err != nil {
			return nil, err
		}
		pools = append(pools, pool)
	}
	return pools, nil
}

func parseRelays(flags []string) (*svc.Relays, error) {
	base := map[string]netip.Addr{}
	for _, text := range flags {
		iface, server, err := svc.ParseRelay(text)
		if err != nil {
			return nil, err
		}
		base[iface] = server
	}
	return svc.NewRelays(base)
}

// serve starts every service before it reports anything as running, so a port that is
// already taken fails the start instead of leaving half a server, then answers control
// requests until ctx ends.
func serve(ctx context.Context, log *slog.Logger, control *svc.Controller, socket string) error {
	ln, err := svc.ListenControl(socket)
	if err != nil {
		return err
	}
	defer os.Remove(socket)
	defer control.Services.StopAll()
	if err := control.Services.StartAll(); err != nil {
		ln.Close()
		return err
	}
	log.Info("serving", "services", control.Services.States(), "names", len(control.Zone.Records()), "control", socket)
	return svc.ServeControl(ctx, ln, control, log)
}

const ctlUsage = `usage: netsvc ctl [-s SOCKET] COMMAND
  status                              the services, their settings and what has been changed
  start|stop SERVICE                  bring one service up or down
  record set NAME ADDRESS [ADDRESS..] give a name these addresses
  record del NAME                     remove a name
  record reset NAME                   put a name back the way the server was started
  pool set SUBNET range=FIRST-LAST router=ADDRESS [dns=ADDRESS[,ADDRESS]] [lease=SECONDS]
                                      lease these addresses to the clients of a subnet
  pool del SUBNET                     stop leasing addresses to a subnet
  pool reset SUBNET                   put a pool back the way the server was started
  relay set INTERFACE SERVER          relay the DHCP requests heard on an interface
  relay del INTERFACE                 stop relaying for an interface
  relay reset INTERFACE               put a relay back the way the server was started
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
	case cmd == "pool" && len(rest) >= 3 && rest[0] == "set":
		spec, err := svc.ParsePoolWords(rest[2:])
		if err != nil {
			return svc.Request{}, err
		}
		return svc.Request{Cmd: "pool.set", Name: rest[1], Pool: &spec}, nil
	case cmd == "relay" && len(rest) == 3 && rest[0] == "set":
		return svc.Request{Cmd: "relay.set", Name: rest[1], Addrs: rest[2:]}, nil
	case (cmd == "pool" || cmd == "relay") && len(rest) == 2 && (rest[0] == "del" || rest[0] == "reset"):
		return svc.Request{Cmd: cmd + "." + rest[0], Name: rest[1]}, nil
	}
	return svc.Request{}, bad
}
