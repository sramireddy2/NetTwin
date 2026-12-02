#!/bin/sh
# h10: corporate host on VLAN 10. Idempotent.
set -e
ip -4 addr flush dev eth1
ip addr add 10.0.10.10/24 dev eth1
ip link set dev eth1 mtu 1500 up
ip route replace default via 10.0.10.1
# Names are resolved by the file server. Written in place: the container runtime
# bind-mounts this file, so it cannot be replaced by a rename.
printf 'nameserver 10.0.40.10\n' > /etc/resolv.conf
# Drop cached path MTUs so probes see the real path after a change.
ip route flush cache
