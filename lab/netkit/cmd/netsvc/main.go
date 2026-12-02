// netsvc runs the services of the twin's file server in one process: a web endpoint, TCP
// and UDP echo, and an authoritative DNS responder for the lab's own names.
//
//	netsvc -a srv.nettwin.test=10.0.40.10 -a files.nettwin.test=10.0.40.10
//
// An empty listen address switches that service off. It runs until it gets SIGINT or
// SIGTERM, then stops accepting and lets requests in flight finish.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/svc"
)

// records collects repeated -a flags.
type records []string

func (r *records) String() string     { return fmt.Sprint(*r) }
func (r *records) Set(v string) error { *r = append(*r, v); return nil }

func main() {
	var zoneRecords records
	httpAddr := flag.String("http", ":80", "listen address of the web endpoint")
	echoAddr := flag.String("echo", ":7", "listen address of the TCP and UDP echo services")
	dnsAddr := flag.String("dns", ":53", "listen address of the DNS responder (UDP)")
	flag.Var(&zoneRecords, "a", "an address record, name=IPv4 address (repeatable)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	zone, err := svc.ParseZone(zoneRecords)
	if err != nil {
		log.Error("bad zone", "err", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, log, *httpAddr, *echoAddr, *dnsAddr, zone); err != nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}

// serve opens every listener first, so a port that is already taken fails the start rather
// than leaving a half-running server, then runs the services until ctx ends or one fails.
func serve(ctx context.Context, log *slog.Logger, httpAddr, echoAddr, dnsAddr string, zone svc.Zone) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	start := func(name string, fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", name, err)
				}
				mu.Unlock()
				cancel()
			}
		}()
	}
	// The services listen on IPv4 only: the twin's nodes have IPv6 switched off.
	if httpAddr != "" {
		ln, err := net.Listen("tcp4", httpAddr)
		if err != nil {
			return err
		}
		hostname, _ := os.Hostname()
		server := svc.NewHTTPServer(hostname)
		start("http", func() error {
			if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
		start("http shutdown", func() error {
			<-ctx.Done()
			grace, done := context.WithTimeout(context.Background(), 3*time.Second)
			defer done()
			return server.Shutdown(grace)
		})
		log.Info("listening", "service", "http", "addr", ln.Addr().String())
	}
	if echoAddr != "" {
		ln, err := net.Listen("tcp4", echoAddr)
		if err != nil {
			return err
		}
		pc, err := net.ListenPacket("udp4", echoAddr)
		if err != nil {
			return err
		}
		start("tcp echo", func() error { return svc.ServeTCPEcho(ctx, ln, 64, 30*time.Second) })
		start("udp echo", func() error { return svc.ServeUDPEcho(ctx, pc) })
		log.Info("listening", "service", "echo", "addr", ln.Addr().String())
	}
	if dnsAddr != "" {
		pc, err := net.ListenPacket("udp4", dnsAddr)
		if err != nil {
			return err
		}
		start("dns", func() error { return svc.ServeDNS(ctx, pc, zone, log) })
		log.Info("listening", "service", "dns", "addr", pc.LocalAddr().String(), "names", len(zone))
	}
	wg.Wait()
	return firstErr
}
