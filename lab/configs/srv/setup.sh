#!/bin/sh
# srv: file server on the server subnet behind r2. Idempotent.
set -e
ip -4 addr flush dev eth1
ip addr add 10.0.40.10/24 dev eth1
ip link set dev eth1 mtu 1500 up
ip route replace default via 10.0.40.1
# The file server's services, in one process (netsvc, built from lab/netkit): a web endpoint
# on TCP 80, so the policy can tell "answers ping" from "the service is reachable", echo on
# TCP and UDP 7, DNS for the lab's own names on UDP 53, and DHCP on UDP 67 for the two
# access VLANs, whose requests reach it through the relay agent on r3. Corporate clients
# are told to resolve names here; the guest pool names no resolver, because the twin has
# no public one and guests may not reach this server. Started once. A re-run puts a
# running server back the way it was started: every service up, every record and pool as
# below, no leases.
if pgrep -x netsvc >/dev/null; then
  netsvc ctl reset >/dev/null
else
  netsvc \
    -a srv.nettwin.test=10.0.40.10 -a files.nettwin.test=10.0.40.10 \
    -pool "10.0.10.0/24 range=10.0.10.100-10.0.10.199 router=10.0.10.1 dns=10.0.40.10" \
    -pool "10.0.20.0/24 range=10.0.20.100-10.0.20.199 router=10.0.20.1" \
    </dev/null >/var/log/netsvc.log 2>&1 &
  # A snapshot asks the server what has changed, so do not return before it can answer.
  i=0
  until netsvc ctl status >/dev/null 2>&1; do
    i=$((i + 1))
    [ "$i" -lt 50 ] || { echo "netsvc did not start; see /var/log/netsvc.log" >&2; exit 1; }
    sleep 0.1
  done
fi
# Drop cached path MTUs so probes see the real path after a change.
ip route flush cache
