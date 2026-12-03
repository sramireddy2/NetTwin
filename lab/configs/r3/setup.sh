#!/bin/sh
# Golden kernel state for r3: trunk sub-interfaces for VLAN 10/20, the guest packet filter
# and the DHCP relay agent for both VLANs.
# Sub-interfaces are recreated so a fault that retagged one is undone. Idempotent.
set -e
# Drop the containerlab management default route (distance 0 in FRR) so the routing
# protocols' default is what gets installed.
ip route del default dev eth0 2>/dev/null || true
setaddr() { ip -4 addr flush dev "$1"; ip addr add "$2" dev "$1"; ip link set dev "$1" mtu "${3:-1500}" up; }
ip -4 addr flush dev lo scope global
ip addr add 10.255.0.3/32 dev lo
setaddr eth1 10.0.13.2/30
setaddr eth2 10.0.23.1/30
ip -4 addr flush dev eth3
ip link set dev eth3 mtu 1500 up
for l in $(ip -o link show type vlan | awk -F': ' '{print $2}' | cut -d@ -f1); do
  ip link del dev "$l"
done
ip link add link eth3 name eth3.10 type vlan id 10
ip link add link eth3 name eth3.20 type vlan id 20
setaddr eth3.10 10.0.10.1/24
setaddr eth3.20 10.0.20.1/24
nft flush ruleset
nft -f /nft.conf
# The gateway relays the DHCP requests of both access VLANs to the server on the file
# server, what "ip helper-address 10.0.40.10" does on a hardware router. FRR has no relay
# agent, so netsvc (built from lab/netkit) runs as one and nothing else. Started once. A
# re-run puts a running agent back the way it was started. It asks the kernel about the
# interfaces for every packet, so recreating the sub-interfaces above does not disturb it.
if pgrep -x netsvc >/dev/null; then
  netsvc ctl reset >/dev/null
else
  netsvc -http "" -echo "" -dns "" \
    -relay eth3.10=10.0.40.10 -relay eth3.20=10.0.40.10 \
    </dev/null >/var/log/netsvc.log 2>&1 &
  # A snapshot asks the agent what has changed, so do not return before it can answer.
  i=0
  until netsvc ctl status >/dev/null 2>&1; do
    i=$((i + 1))
    [ "$i" -lt 50 ] || { echo "netsvc did not start; see /var/log/netsvc.log" >&2; exit 1; }
    sleep 0.1
  done
fi
# Drop cached path MTUs so probes see the real path after a change.
ip route flush cache
