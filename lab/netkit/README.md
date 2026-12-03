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
netprobe dhcp [-W 2] [-n 2] INTERFACE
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
- `dhcp` asks for a lease on one interface the way a machine that was just plugged in
  does: DISCOVER and REQUEST by broadcast, with the broadcast flag set so the answers come
  back as broadcasts too. The socket is bound to the interface (`SO_BINDTODEVICE`), because
  a broadcast has no route. It reports the address, subnet, router and name servers it was
  given, the server that answered and the relay agent the answer came through, and it
  configures nothing. The client is identified by the interface's hardware address, so
  asking again gets the same lease.

  ```console
  $ netprobe dhcp eth1
  {"iface":"eth1","mac":"aa:c1:ab:59:28:18","acked":true,"address":"10.0.10.100","netmask":"255.255.255.0","subnet":"10.0.10.0/24","router":"10.0.10.1","nameservers":["10.0.40.10"],"lease_s":3600,"server":"10.0.40.10","relay":"10.0.10.1","rtt_ms":2.334}
  ```

  `error` is `no_offer` when nobody answered, `no_ack` when an offer was never confirmed
  and `nak` when the server refused the address it had offered.
- One event loop (`internal/probe/burst.go`) drives every burst: a ticker to send, a
  channel of arrivals from the reading goroutine, a deadline after the last request.

## netsvc

The twin's services in one process. On the file server: a web endpoint on TCP 80, echo on
TCP and UDP 7, an authoritative DNS responder on UDP 53 for the names given with `-a`, and
a DHCP server on UDP 67 for the pools given with `-pool`. On the gateway router: a DHCP
relay agent for the interfaces given with `-relay`, and nothing else.

```sh
netsvc -a srv.nettwin.test=10.0.40.10 -a files.nettwin.test=10.0.40.10 \
    -pool "10.0.10.0/24 range=10.0.10.100-10.0.10.199 router=10.0.10.1 dns=10.0.40.10" \
    -pool "10.0.20.0/24 range=10.0.20.100-10.0.20.199 router=10.0.20.1"

netsvc -http "" -echo "" -dns "" -relay eth3.10=10.0.40.10 -relay eth3.20=10.0.40.10
```

While it runs, the same binary changes it over a Unix socket (`/run/netsvc.sock`, owner
only):

```sh
netsvc ctl status                                   # services, records, and what was changed
netsvc ctl stop dns                                 # also: start; dns, http, echo, dhcp, relay
netsvc ctl record set files.nettwin.test 10.0.40.11 # give a name exactly these addresses
netsvc ctl record del files.nettwin.test            # the name now answers NXDOMAIN
netsvc ctl record reset files.nettwin.test          # back to what the server was started with
netsvc ctl pool set 10.0.10.0/24 range=10.0.10.100-10.0.10.199 router=10.0.10.254 dns=10.0.40.10
netsvc ctl pool del 10.0.20.0/24                    # that subnet's clients get no answer
netsvc ctl pool reset 10.0.10.0/24
netsvc ctl relay set eth3.10 10.0.40.11             # relay that interface to another server
netsvc ctl relay del eth3.10                        # stop relaying it
netsvc ctl relay reset eth3.10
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

### DHCP

Messages are encoded and decoded in `internal/dhcpmsg` (RFC 2131, with the options a client
needs to configure itself). The parser fails closed: an option with a length that cannot be
right makes the whole message malformed, and a test feeds it every truncated prefix of a
valid message.

The **server** (`internal/svc/dhcp.go`) answers requests that reached it through a relay
agent and picks the pool by the agent's address in `giaddr`, which is the gateway's address
on the client's network. It sends its answers back to that address. One client holds one
lease, keyed by hardware address, and is offered the same address again while the lease
lives; otherwise it gets the address it asks for if that is free, else the lowest free one.
A request for an address it cannot give is refused with a NAK, an offer the client did not
take is withdrawn, and leases end on release, on expiry and when the pool changes under
them. Leases are kept in memory and listed by `netsvc ctl status`; they are not part of
`changed`, because they are what clients did, not how the server is configured. A router or
name server outside the pool's subnet is accepted: a DHCP server hands out what it is told
to, and that is one of the mistakes the benchmark plants.

The **relay agent** (`internal/svc/relay.go`) is what `ip helper-address` is on a hardware
router, which FRR does not provide. It hears client broadcasts on the interfaces it is
configured for, stamps its own address on that interface into `giaddr`, counts a hop and
forwards the request to the server; everything else in the message, unknown options
included, is carried over byte for byte. An answer is handed back by broadcast on the
interface that holds the `giaddr` address, and only if it comes from the server configured
for that interface.

One socket hears every interface. The kernel says which interface each datagram arrived on
(`IP_PKTINFO`), and the same control message tells `sendmsg` which interface a broadcast
leaves by and from which address, since a broadcast has no route (`relay_linux.go`, with
the control message built by hand). The agent looks interfaces up for every packet, so one
that is deleted and created again, as the twin does when it restores a VLAN, keeps
relaying without a restart.

What it leaves out: it always broadcasts to a client that has no address yet, where a full
agent may unicast to the offered address; it adds no relay agent information (option 82);
and the server has no pool for its own segment.

## Working on it

```sh
gofmt -l . && go vet ./... && go test -race ./...
sudo env "PATH=$PATH" go test -run TestPing ./internal/probe/   # the raw-socket tests
```

The ICMP tests skip themselves without `CAP_NET_RAW`. The image build runs `go vet` and
`go test` first, so the lab cannot be built from code that fails them.
