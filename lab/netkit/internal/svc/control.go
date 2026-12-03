package svc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"time"
)

// The control channel is a Unix socket that takes one request and gives one reply, each a
// single line of JSON. It is how the twin stops a service or changes a DNS record, an
// address pool or a relay while the server runs, and how a snapshot reads what has been
// changed.

const (
	controlDeadline = 5 * time.Second
	maxRequestBytes = 64 * 1024
)

// Request is one control command.
type Request struct {
	// Cmd is status, reset, start, stop, or one of set, del and reset after "record.",
	// "pool." or "relay.".
	Cmd string `json:"cmd"`
	// Name is the service, the DNS name, the pool's subnet or the relay's interface.
	Name string `json:"name,omitempty"`
	// Addrs is the addresses of a record, or the one server of a relay.
	Addrs []string  `json:"addrs,omitempty"`
	Pool  *PoolSpec `json:"pool,omitempty"`
}

// Changed is what differs from the way the server was started. A pool or a relay that
// was removed is listed as null.
type Changed struct {
	Stopped []string             `json:"stopped,omitempty"`
	Records map[string][]string  `json:"records,omitempty"`
	Pools   map[string]*PoolSpec `json:"pools,omitempty"`
	Relays  map[string]*string   `json:"relays,omitempty"`
}

func (c *Changed) empty() bool {
	return len(c.Stopped) == 0 && len(c.Records) == 0 && len(c.Pools) == 0 && len(c.Relays) == 0
}

// State is the server as it is now. Pools and leases are there on a server that leases
// addresses and relays on one that relays; Changed is absent when nothing has been
// changed.
type State struct {
	Services map[string]string   `json:"services"`
	Records  map[string][]string `json:"records"`
	Pools    map[string]PoolSpec `json:"pools,omitempty"`
	Leases   []Lease             `json:"leases,omitempty"`
	Relays   map[string]string   `json:"relays,omitempty"`
	Changed  *Changed            `json:"changed,omitempty"`
}

// Reply answers one Request. State is the state after the command.
type Reply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	State *State `json:"state,omitempty"`
}

// Controller carries out control commands against the services, the zone and, on a server
// that has them, the address pools and the relays. DHCP and Relays may be nil.
type Controller struct {
	Services *Manager
	Zone     *Store
	DHCP     *DHCPServer
	Relays   *Relays
}

// State reports the services, what they are configured with and what has been changed
// since the start.
func (c *Controller) State() *State {
	st := &State{Services: c.Services.States(), Records: c.Zone.Records()}
	changed := &Changed{Stopped: c.Services.Stopped(), Records: c.Zone.Changed()}
	if c.DHCP != nil {
		st.Pools, st.Leases = c.DHCP.Pools().View(), c.DHCP.Leases()
		changed.Pools = c.DHCP.Pools().Changed()
	}
	if c.Relays != nil {
		st.Relays, changed.Relays = c.Relays.View(), c.Relays.Changed()
	}
	if !changed.empty() {
		st.Changed = changed
	}
	return st
}

// Handle carries out one request.
func (c *Controller) Handle(req Request) Reply {
	if err := c.do(req); err != nil {
		return Reply{Error: err.Error()}
	}
	return Reply{OK: true, State: c.State()}
}

func (c *Controller) do(req Request) error {
	switch req.Cmd {
	case "status":
		return nil
	case "reset":
		c.Zone.ResetAll()
		if c.DHCP != nil {
			c.DHCP.Reset()
		}
		if c.Relays != nil {
			c.Relays.ResetAll()
		}
		return c.Services.StartAll()
	case "start":
		return c.Services.Start(req.Name)
	case "stop":
		return c.Services.Stop(req.Name)
	case "record.set":
		addrs := make([]netip.Addr, 0, len(req.Addrs))
		for _, a := range req.Addrs {
			addr, err := netip.ParseAddr(a)
			if err != nil {
				return fmt.Errorf("%q is not an IP address", a)
			}
			addrs = append(addrs, addr)
		}
		return c.Zone.Set(req.Name, addrs)
	case "record.del":
		return c.Zone.Delete(req.Name)
	case "record.reset":
		return c.Zone.Reset(req.Name)
	case "pool.set", "pool.del", "pool.reset":
		if c.DHCP == nil {
			return errors.New("this server leases no addresses")
		}
		return c.pool(req)
	case "relay.set", "relay.del", "relay.reset":
		if c.Relays == nil {
			return errors.New("this server relays nothing")
		}
		return c.relay(req)
	}
	return fmt.Errorf("unknown command %q", req.Cmd)
}

func (c *Controller) pool(req Request) error {
	pools := c.DHCP.Pools()
	switch req.Cmd {
	case "pool.del":
		return pools.Delete(req.Name)
	case "pool.reset":
		return pools.Reset(req.Name)
	}
	if req.Pool == nil {
		return errors.New("pool.set needs the pool")
	}
	pool, err := NewPool(req.Name, *req.Pool)
	if err != nil {
		return err
	}
	pools.Set(pool)
	return nil
}

func (c *Controller) relay(req Request) error {
	switch req.Cmd {
	case "relay.del":
		return c.Relays.Delete(req.Name)
	case "relay.reset":
		return c.Relays.Reset(req.Name)
	}
	if len(req.Addrs) != 1 {
		return errors.New("relay.set takes one server address")
	}
	server, err := netip.ParseAddr(req.Addrs[0])
	if err != nil {
		return fmt.Errorf("%q is not an IP address", req.Addrs[0])
	}
	return c.Relays.Set(req.Name, server)
}

// ListenControl opens the control socket at path, readable and writable by its owner
// only. A socket file left behind by a server that is gone is replaced; one that a
// running server still answers on is an error, because two servers would fight over the
// same ports anyway.
func ListenControl(path string) (net.Listener, error) {
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		conn.Close()
		return nil, fmt.Errorf("another server is already answering on %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// ServeControl answers control requests arriving on ln until ctx ends. Requests are
// handled one at a time, in the order they connect.
func ServeControl(ctx context.Context, ln net.Listener, c *Controller, log *slog.Logger) error {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		reply := Reply{}
		req, err := readRequest(conn)
		if err != nil {
			reply.Error = err.Error()
		} else {
			reply = c.Handle(req)
			if req.Cmd != "status" {
				log.Info("control", "cmd", req.Cmd, "name", req.Name, "addrs", req.Addrs, "pool", req.Pool, "ok", reply.OK, "err", reply.Error)
			}
		}
		conn.SetWriteDeadline(time.Now().Add(controlDeadline))
		_ = json.NewEncoder(conn).Encode(reply)
		conn.Close()
	}
}

func readRequest(conn net.Conn) (Request, error) {
	var req Request
	conn.SetReadDeadline(time.Now().Add(controlDeadline))
	line, err := bufio.NewReader(io.LimitReader(conn, maxRequestBytes)).ReadBytes('\n')
	if err != nil {
		return req, errors.New("a request is one line of JSON")
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return req, errors.New("a request is one line of JSON")
	}
	return req, nil
}

// Call sends one request to the server listening on the socket at path and returns its
// reply. An error means the server could not be asked; a refused command comes back as a
// reply with OK false.
func Call(ctx context.Context, path string, req Request) (Reply, error) {
	var reply Reply
	dialer := net.Dialer{Timeout: controlDeadline}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return reply, fmt.Errorf("no server answers on %s: %w", path, err)
	}
	defer conn.Close()
	// A stop waits for requests in flight, so a reply may take a few seconds.
	conn.SetDeadline(time.Now().Add(3 * controlDeadline))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return reply, err
	}
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		return reply, fmt.Errorf("no reply from the server: %w", err)
	}
	return reply, nil
}
