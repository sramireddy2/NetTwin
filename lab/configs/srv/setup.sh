#!/bin/sh
# srv: file server on the server subnet behind r2. Idempotent.
set -e
ip -4 addr flush dev eth1
ip addr add 10.0.40.10/24 dev eth1
ip link set dev eth1 mtu 1500 up
ip route replace default via 10.0.40.1
# The file server's services, in one process (netsvc, built from lab/netkit): a web endpoint
# on TCP 80, so the policy can tell "answers ping" from "the service is reachable", echo on
# TCP and UDP 7, and DNS for the lab's own names on UDP 53. Started once; it survives re-runs.
pgrep -x netsvc >/dev/null || netsvc \
  -a srv.nettwin.test=10.0.40.10 -a files.nettwin.test=10.0.40.10 \
  </dev/null >/var/log/netsvc.log 2>&1 &
# Drop cached path MTUs so probes see the real path after a change.
ip route flush cache
