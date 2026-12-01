#!/bin/sh
# srv: file server on the server subnet behind r2. Idempotent.
set -e
ip -4 addr flush dev eth1
ip addr add 10.0.40.10/24 dev eth1
ip link set dev eth1 mtu 1500 up
ip route replace default via 10.0.40.1
# A TCP listener on port 80 stands in for the file server's web interface, so the policy can
# tell "answers ping" from "the service is reachable". Started once; it survives re-runs.
pgrep -f "nc -lk -p 80" >/dev/null || nc -lk -p 80 -e /bin/cat </dev/null >/dev/null 2>&1 &
# Drop cached path MTUs so probes see the real path after a change.
ip route flush cache
