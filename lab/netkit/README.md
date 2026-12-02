# netkit

The two programs the twin's nodes run that are not off-the-shelf tools. Go, standard
library only, built into the lab images by `make images`.

## netprobe

Measures one path and prints what it saw as one line of JSON. The verifier's reachability,
path-MTU, loss and latency rules all run it, and agents can run it through
`run_show_command`.

```sh
netprobe icmp [-c 3] [-i 1] [-W 1] [-s 56] [-df] [-t 0] ADDRESS
netprobe tcp  [-W 2] ADDRESS PORT
netprobe udp  [-c 5] [-i 0.2] [-W 1] [-s 32] ADDRESS PORT
netprobe dns  [-W 2] [-p 53] [-n 2] SERVER NAME
netprobe resolve [-W 2] [-n 2] NAME
```

Exit status 0 means the target answered, 1 that it did not, 2 that the probe could not run.

```console
$ netprobe icmp -c 400 -i 0.005 10.0.40.10
{"target":"10.0.40.10","sent":400,"received":392,"lost":8,"loss_pct":2,"rtt_ms":{"min":0.019,"avg":0.067,"max":0.533,"p95":0.148,"jitter":0.033}}

$ netprobe icmp -c 2 -df -s 1472 10.0.40.10
{"target":"10.0.40.10","sent":2,"received":0,"lost":2,"loss_pct":100,"errors":[{"from":"10.0.23.2","kind":"frag_needed","mtu":1400,"count":1}],"send_errors":[{"kind":"message_too_long","count":1}]}

$ netprobe icmp -c 2 -t 3 198.51.100.10
{"target":"198.51.100.10","sent":2,"received":0,"lost":2,"loss_pct":100,"errors":[{"from":"10.0.14.2","kind":"ttl_exceeded","count":2}]}

$ netprobe dns 10.0.40.10 srv.nettwin.test
{"server":"10.0.40.10:53","name":"srv.nettwin.test","rcode":"NOERROR","answers":["10.0.40.10"],"rtt_ms":0.195,"tries":1}
```

The second and third examples are the reason it exists. `ping` says a packet was lost;
netprobe reads the ICMP error that came back and says which router sent it and why.

How it works:

- **ICMP** goes over a raw socket (`ip4:icmp`, so it needs `CAP_NET_RAW`). Echo requests are
  built and checksummed by hand in `internal/icmp`. Every raw ICMP socket in a network
  namespace sees every reply, so each probe puts a random token in its payload and several
  probes can run on one host at once. Errors are matched through the IP header and the
  first eight bytes of the original packet that routers quote back.
- `-df` sets `IP_MTU_DISCOVER` to `IP_PMTUDISC_DO`: the packet goes out with DF set and the
  kernel refuses to send one larger than the path MTU it already knows.
- **UDP** needs an echo service on the other end (netsvc has one). A port nobody listens on
  answers with ICMP "port unreachable", which a connected UDP socket reports as a refused
  connection, so the burst stops at the first one.
- **DNS** queries are encoded and decoded in `internal/dnsmsg`, without the system resolver,
  so the answer is about that one server and the path to it.
- `resolve` is the other half: it reads the nameserver lines of the host's own
  `/etc/resolv.conf` and asks those servers in order, as a stub resolver does. A server that
  stays silent or cannot be reached is passed over and listed under `failed`; the first one
  that answers is believed, "no such name" included. So `dns` tests a server and `resolve`
  tests what an application on this host would get.
- One event loop (`internal/probe/burst.go`) drives every burst: a ticker to send, a
  channel of arrivals from the reading goroutine, a deadline after the last request.

## netsvc

The file server's services in one process: a web endpoint on TCP 80, echo on TCP and UDP 7,
and an authoritative DNS responder on UDP 53 for the names given with `-a`.

```sh
netsvc -a srv.nettwin.test=10.0.40.10 -a files.nettwin.test=10.0.40.10
```

While it runs, the same binary changes it over a Unix socket (`/run/netsvc.sock`, owner
only):

```sh
netsvc ctl status                                   # services, records, and what was changed
netsvc ctl stop dns                                 # also: start; services are dns, http, echo
netsvc ctl record set files.nettwin.test 10.0.40.11 # give a name exactly these addresses
netsvc ctl record del files.nettwin.test            # the name now answers NXDOMAIN
netsvc ctl record reset files.nettwin.test          # back to what the server was started with
netsvc ctl reset                                    # everything back
```

```console
$ netsvc ctl stop dns
{"services":{"dns":"stopped","echo":"running","http":"running"},"records":{"files.nettwin.test":["10.0.40.10"],"srv.nettwin.test":["10.0.40.10"]},"changed":{"stopped":["dns"]}}
```

Stopping a service closes its sockets, so the network sees what it would see from a daemon
that is down: a refused TCP connection, ICMP "port unreachable" for UDP. Every command
prints the state afterwards; `changed` lists what differs from the way the server was
started and is absent when nothing does. That is what a snapshot of the twin records, so a
stopped service or an edited record is rolled back like any other change. The protocol is
one line of JSON each way (`internal/svc/control.go`), requests are handled one at a time,
and a start that cannot bind its port fails with the reason instead of reporting a service
as running.

All listeners are opened before any service starts, so a port already in use fails the
start. `SIGTERM` stops accepting and lets requests in flight finish. The TCP echo service
caps concurrent connections and closes idle ones. The DNS responder answers `NXDOMAIN` for
unknown names, an empty `NOERROR` for a known name with no record of the type asked for,
`FORMERR`, `NOTIMP` and `REFUSED` where they apply, and never answers a response.

## Working on it

```sh
gofmt -l . && go vet ./... && go test -race ./...
sudo env "PATH=$PATH" go test -run TestPing ./internal/probe/   # the raw-socket tests
```

The ICMP tests skip themselves without `CAP_NET_RAW`. The image build runs `go vet` and
`go test` first, so the lab cannot be built from code that fails them.
