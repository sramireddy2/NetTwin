package svc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// ServeTCPEcho accepts connections on ln and writes back whatever each one sends. At most
// maxConns are served at once; a connection that stays silent for idle is closed, so a
// client that connects and goes away cannot hold a slot forever.
func ServeTCPEcho(ctx context.Context, ln net.Listener, maxConns int, idle time.Duration) error {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	slots := make(chan struct{}, maxConns)
	var active sync.WaitGroup
	defer active.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			conn.Close() // full: refuse rather than queue without bound
			continue
		}
		active.Add(1)
		go func() {
			defer active.Done()
			defer func() { <-slots }()
			echo(ctx, conn, idle)
		}()
	}
}

// echo copies conn to itself, resetting the idle deadline whenever data arrives.
func echo(ctx context.Context, conn net.Conn, idle time.Duration) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	buf := make([]byte, 16*1024)
	for {
		conn.SetDeadline(time.Now().Add(idle))
		n, err := conn.Read(buf)
		if n > 0 {
			if _, werr := conn.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// NewHTTPServer is the file server's web endpoint: enough of one to tell "the port is
// open" from "the service answers". Timeouts are set because a server without them can be
// held open by one slow client.
func NewHTTPServer(hostname string) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "%s file server\n", hostname)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok\n")
	})
	return &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
}
