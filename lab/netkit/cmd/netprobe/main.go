// netprobe measures one path and prints what it saw as a single line of JSON.
//
//	netprobe icmp [-c 3] [-i 1] [-W 1] [-s 56] [-df] [-t 0] ADDRESS
//	netprobe tcp  [-W 2] ADDRESS PORT
//	netprobe udp  [-c 5] [-i 0.2] [-W 1] [-s 32] ADDRESS PORT
//	netprobe dns  [-W 2] [-p 53] [-n 2] SERVER NAME
//	netprobe resolve [-W 2] [-n 2] NAME
//	netprobe dhcp [-W 2] [-n 2] INTERFACE
//
// dns asks the one server it is given; resolve asks the servers this host is configured
// with, in /etc/resolv.conf, the way an application on it would. dhcp asks for a lease on
// an interface, as a machine plugged in there would, and reports what it is given without
// configuring anything.
//
// Flags mirror ping where they can. The exit status is 0 when the target answered, 1 when
// it did not, and 2 when the probe itself could not run.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/probe"
)

const (
	exitAnswered = 0
	exitSilent   = 1
	exitUsage    = 2
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: netprobe icmp|tcp|udp|dns|resolve|dhcp [flags] TARGET ...")
		return exitUsage
	}
	var (
		result   any
		answered bool
		err      error
	)
	switch args[0] {
	case "icmp":
		result, answered, err = runICMP(ctx, args[1:], stderr)
	case "tcp":
		result, answered, err = runTCP(ctx, args[1:], stderr)
	case "udp":
		result, answered, err = runUDP(ctx, args[1:], stderr)
	case "dns":
		result, answered, err = runDNS(ctx, args[1:], stderr)
	case "resolve":
		result, answered, err = runResolve(ctx, args[1:], stderr)
	case "dhcp":
		result, answered, err = runDHCP(ctx, args[1:], stderr)
	default:
		err = fmt.Errorf("unknown probe %q: want icmp, tcp, udp, dns, resolve or dhcp", args[0])
	}
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stderr, "netprobe:", err)
		}
		return exitUsage
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintln(stderr, "netprobe:", err)
		return exitUsage
	}
	if answered {
		return exitAnswered
	}
	return exitSilent
}

func seconds(s float64) time.Duration {
	return time.Duration(s * float64(time.Second))
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("netprobe "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func parseAddr(s string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(s)
	if err != nil || !addr.Is4() {
		return netip.Addr{}, fmt.Errorf("target must be an IPv4 address, got %q", s)
	}
	return addr, nil
}

func parsePort(s string) (int, error) {
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("port must be between 1 and 65535, got %q", s)
	}
	return port, nil
}

func runICMP(ctx context.Context, args []string, stderr io.Writer) (any, bool, error) {
	fs := newFlags("icmp", stderr)
	count := fs.Int("c", 3, "echo requests to send")
	interval := fs.Float64("i", 1, "seconds between requests")
	wait := fs.Float64("W", 1, "seconds to wait for replies after the last request")
	size := fs.Int("s", 56, "payload bytes")
	df := fs.Bool("df", false, "set the don't-fragment bit, to test the path MTU")
	ttl := fs.Int("t", 0, "initial TTL (0 keeps the system default)")
	if err := fs.Parse(args); err != nil {
		return nil, false, err
	}
	if fs.NArg() != 1 {
		return nil, false, errors.New("icmp takes exactly one target address")
	}
	target, err := parseAddr(fs.Arg(0))
	if err != nil {
		return nil, false, err
	}
	res, err := probe.Ping(ctx, target, probe.ICMPOptions{
		Count: *count, Interval: seconds(*interval), Timeout: seconds(*wait),
		Size: *size, DF: *df, TTL: *ttl,
	})
	if err != nil {
		return nil, false, err
	}
	return res, res.Received > 0, nil
}

func runTCP(ctx context.Context, args []string, stderr io.Writer) (any, bool, error) {
	fs := newFlags("tcp", stderr)
	wait := fs.Float64("W", 2, "seconds to wait for the handshake")
	if err := fs.Parse(args); err != nil {
		return nil, false, err
	}
	if fs.NArg() != 2 {
		return nil, false, errors.New("tcp takes a target address and a port")
	}
	target, err := parseAddr(fs.Arg(0))
	if err != nil {
		return nil, false, err
	}
	port, err := parsePort(fs.Arg(1))
	if err != nil {
		return nil, false, err
	}
	res := probe.TCPConnect(ctx, target, port, seconds(*wait))
	return res, res.Open, nil
}

func runUDP(ctx context.Context, args []string, stderr io.Writer) (any, bool, error) {
	fs := newFlags("udp", stderr)
	count := fs.Int("c", 5, "datagrams to send")
	interval := fs.Float64("i", 0.2, "seconds between datagrams")
	wait := fs.Float64("W", 1, "seconds to wait for echoes after the last datagram")
	size := fs.Int("s", 32, "payload bytes")
	if err := fs.Parse(args); err != nil {
		return nil, false, err
	}
	if fs.NArg() != 2 {
		return nil, false, errors.New("udp takes a target address and a port")
	}
	target, err := parseAddr(fs.Arg(0))
	if err != nil {
		return nil, false, err
	}
	port, err := parsePort(fs.Arg(1))
	if err != nil {
		return nil, false, err
	}
	res, err := probe.UDPEcho(ctx, target, port, probe.UDPOptions{
		Count: *count, Interval: seconds(*interval), Timeout: seconds(*wait), Size: *size,
	})
	if err != nil {
		return nil, false, err
	}
	return res, res.Received > 0, nil
}

func runDNS(ctx context.Context, args []string, stderr io.Writer) (any, bool, error) {
	fs := newFlags("dns", stderr)
	wait := fs.Float64("W", 2, "seconds to wait for each answer")
	port := fs.Int("p", 53, "server port")
	tries := fs.Int("n", 2, "times to ask before giving up")
	if err := fs.Parse(args); err != nil {
		return nil, false, err
	}
	if fs.NArg() != 2 {
		return nil, false, errors.New("dns takes a server address and a name")
	}
	server, err := parseAddr(fs.Arg(0))
	if err != nil {
		return nil, false, err
	}
	if *port < 1 || *port > 65535 || *tries < 1 || *tries > 5 || *wait <= 0 {
		return nil, false, errors.New("dns: port 1-65535, tries 1-5, a positive wait")
	}
	res := probe.DNSQuery(ctx, netip.AddrPortFrom(server, uint16(*port)), fs.Arg(1), seconds(*wait), *tries)
	return res, res.Resolved(), nil
}

func runResolve(ctx context.Context, args []string, stderr io.Writer) (any, bool, error) {
	fs := newFlags("resolve", stderr)
	wait := fs.Float64("W", 2, "seconds to wait for each answer")
	tries := fs.Int("n", 2, "times to ask each server before moving on")
	conf := fs.String("f", "/etc/resolv.conf", "resolver configuration to read")
	if err := fs.Parse(args); err != nil {
		return nil, false, err
	}
	if fs.NArg() != 1 {
		return nil, false, errors.New("resolve takes exactly one name")
	}
	if *tries < 1 || *tries > 5 || *wait <= 0 {
		return nil, false, errors.New("resolve: tries 1-5, a positive wait")
	}
	file, err := os.Open(*conf)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	var servers []netip.AddrPort
	for _, addr := range probe.ParseResolvConf(file) {
		servers = append(servers, netip.AddrPortFrom(addr, 53))
	}
	res := probe.Resolve(ctx, servers, fs.Arg(0), seconds(*wait), *tries)
	return res, res.Resolved(), nil
}

func runDHCP(ctx context.Context, args []string, stderr io.Writer) (any, bool, error) {
	fs := newFlags("dhcp", stderr)
	wait := fs.Float64("W", 2, "seconds to wait for each answer")
	tries := fs.Int("n", 2, "times to send each message before giving up")
	if err := fs.Parse(args); err != nil {
		return nil, false, err
	}
	if fs.NArg() != 1 {
		return nil, false, errors.New("dhcp takes exactly one interface")
	}
	res, err := probe.Lease(ctx, probe.DHCPOptions{Iface: fs.Arg(0), Timeout: seconds(*wait), Tries: *tries})
	if err != nil {
		return nil, false, err
	}
	return res, res.Acked, nil
}
