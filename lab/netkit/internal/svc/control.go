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
// single line of JSON. It is how the twin stops a service or changes a DNS record while
// the server runs, and how a snapshot reads what has been changed.

const (
	controlDeadline = 5 * time.Second
	maxRequestBytes = 64 * 1024
)

// Request is one control command.
type Request struct {
	// Cmd is status, reset, start, stop, record.set, record.del or record.reset.
	Cmd   string   `json:"cmd"`
	Name  string   `json:"name,omitempty"`
	Addrs []string `json:"addrs,omitempty"`
}

// Changed is what differs from the way the server was started.
type Changed struct {
	Stopped []string            `json:"stopped,omitempty"`
	Records map[string][]string `json:"records,omitempty"`
}

// State is the server as it is now. Changed is absent when nothing has been changed.
type State struct {
	Services map[string]string   `json:"services"`
	Records  map[string][]string `json:"records"`
	Changed  *Changed            `json:"changed,omitempty"`
}

// Reply answers one Request. State is the state after the command.
type Reply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	State *State `json:"state,omitempty"`
}

// Controller carries out control commands against the services and the zone.
type Controller struct {
	Services *Manager
	Zone     *Store
}

// State reports the services, the records and what has been changed since the start.
func (c *Controller) State() *State {
	st := &State{Services: c.Services.States(), Records: c.Zone.Records()}
	stopped, records := c.Services.Stopped(), c.Zone.Changed()
	if len(stopped) > 0 || len(records) > 0 {
		st.Changed = &Changed{Stopped: stopped}
		if len(records) > 0 {
			st.Changed.Records = records
		}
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
	}
	return fmt.Errorf("unknown command %q", req.Cmd)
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
				log.Info("control", "cmd", req.Cmd, "name", req.Name, "addrs", req.Addrs, "ok", reply.OK, "err", reply.Error)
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
