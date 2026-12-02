package svc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

// A Service is one of the file server's listeners, which can be stopped and started while
// the process runs. Stopping one closes its sockets, so the network sees exactly what it
// would see if that daemon had been shut down: a refused connection, or ICMP "port
// unreachable" for UDP.
type Service struct {
	Name string
	// Open binds the service's sockets and returns the function that serves them until
	// its context ends. The two are split so that a start which cannot bind fails at once
	// and says why, before anything is reported as running.
	Open func() (serve func(ctx context.Context) error, err error)
}

// Manager starts and stops a fixed set of services.
type Manager struct {
	log *slog.Logger

	// op serialises starts and stops from beginning to end, so a start never tries to bind
	// a port that a stop is still closing. mu guards the fields below and is held briefly.
	op    sync.Mutex
	mu    sync.Mutex
	names []string
	units map[string]*unit
}

type unit struct {
	svc    Service
	cancel context.CancelFunc // nil while stopped
	done   chan struct{}      // closed when the serving goroutine has returned
}

// NewManager holds the given services, all stopped.
func NewManager(log *slog.Logger, services ...Service) *Manager {
	m := &Manager{log: log, units: map[string]*unit{}}
	for _, s := range services {
		m.names = append(m.names, s.Name)
		m.units[s.Name] = &unit{svc: s}
	}
	slices.Sort(m.names)
	return m
}

// Start brings one service up. Starting a running service does nothing.
func (m *Manager) Start(name string) error {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.start(name)
}

func (m *Manager) start(name string) error {
	u, ok := m.units[name]
	if !ok {
		return fmt.Errorf("no service %q: there is %v", name, m.names)
	}
	if u.cancel != nil {
		return nil
	}
	serve, err := u.svc.Open()
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	u.cancel, u.done = cancel, done
	go func() {
		defer close(done)
		err := serve(ctx)
		if err == nil {
			return
		}
		// The service ended on its own. Record it as stopped, unless it has been stopped
		// or restarted since, in which case the unit is no longer this goroutine's.
		m.log.Error("service failed", "service", name, "err", err)
		m.mu.Lock()
		defer m.mu.Unlock()
		if u.done == done {
			u.cancel = nil
			cancel()
		}
	}()
	return nil
}

// Stop brings one service down and returns when its sockets are closed. Stopping a
// stopped service does nothing.
func (m *Manager) Stop(name string) error {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.Lock()
	u, ok := m.units[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("no service %q: there is %v", name, m.names)
	}
	cancel, done := u.cancel, u.done
	u.cancel = nil
	m.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	<-done
	return nil
}

// StartAll starts every stopped service, and stops at the first that cannot start.
func (m *Manager) StartAll() error {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range m.names {
		if err := m.start(name); err != nil {
			return err
		}
	}
	return nil
}

// StopAll stops every running service.
func (m *Manager) StopAll() {
	for _, name := range m.names {
		_ = m.Stop(name)
	}
}

// States maps each service to "running" or "stopped".
func (m *Manager) States() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.units))
	for name, u := range m.units {
		out[name] = "stopped"
		if u.cancel != nil {
			out[name] = "running"
		}
	}
	return out
}

// Stopped lists the services that are not running, sorted.
func (m *Manager) Stopped() []string {
	var out []string
	for name, state := range m.States() {
		if state == "stopped" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// DNSService is the authoritative responder on a UDP address.
func DNSService(addr string, zone Answerer, log *slog.Logger) Service {
	return Service{Name: "dns", Open: func() (func(context.Context) error, error) {
		pc, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			defer pc.Close()
			return ServeDNS(ctx, pc, zone, log)
		}, nil
	}}
}

// EchoService is echo on the same port over TCP and UDP.
func EchoService(addr string) Service {
	return Service{Name: "echo", Open: func() (func(context.Context) error, error) {
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			return nil, err
		}
		pc, err := net.ListenPacket("udp4", addr)
		if err != nil {
			ln.Close()
			return nil, err
		}
		return func(ctx context.Context) error {
			defer ln.Close()
			defer pc.Close()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			errs := make(chan error, 2)
			go func() { errs <- ServeTCPEcho(ctx, ln, 64, 30*time.Second) }()
			go func() { errs <- ServeUDPEcho(ctx, pc) }()
			first := <-errs
			cancel() // one half failing takes the other down with it
			return errors.Join(first, <-errs)
		}, nil
	}}
}

// HTTPService is the web endpoint. Every start gets a fresh server, because a server that
// has been shut down cannot serve again.
func HTTPService(addr, hostname string) Service {
	return Service{Name: "http", Open: func() (func(context.Context) error, error) {
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			return nil, err
		}
		server := NewHTTPServer(hostname)
		return func(ctx context.Context) error { return serveHTTP(ctx, server, ln, 3*time.Second) }, nil
	}}
}

// serveHTTP serves until ctx ends, then stops accepting and gives requests in flight up to
// grace to finish.
func serveHTTP(ctx context.Context, server *http.Server, ln net.Listener, grace time.Duration) error {
	defer ln.Close()
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	limit, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := server.Shutdown(limit); err != nil {
		server.Close() // a request outlived the grace period
	}
	<-served
	return nil
}
