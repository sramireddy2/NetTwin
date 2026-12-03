---
name: diagnose-solo
description: Single-agent baseline of /diagnose. Diagnose a reported network symptom inside the NetTwin digital twin yourself with the twinlab and netverify tools, no subagents, then export the verified fix for operator approval. Use as /diagnose-solo <symptom> [--no-verifier].
argument-hint: <symptom text> [--no-verifier]
disable-model-invocation: true
---

# /diagnose-solo

Symptom and options: $ARGUMENTS

You diagnose and fix this alone: no Agent tool, no subagents. Use only the twinlab and
netverify MCP tools. Do not use Bash, Read, Write, Edit, Glob, Grep or web tools. Do not
inject faults and do not approve exports; both belong to the operator.

If `--no-verifier` is among the arguments, still apply the change in step 4, then skip
step 5 entirely: no netverify calls, no export. Report the change unverified. That is the
ablation configuration of the benchmark.

## 1. Baseline
Read the twinlab resource `lab://topology` (ReadMcpResourceTool with server `twinlab`) and
note nodes, links with both interface names, subnets, OSPF areas, BGP AS numbers, VLANs and
host addresses, and for each node its `resolver` (the nameserver it is meant to ask) and
whether it runs `services` (the file server: web, DNS, DHCP; the gateway r3: the DHCP relay
agent). Call `snapshot` and record its id as S0.

## 2. Investigate
Use `run_show_command` across the three layers; prefer filtered commands, output is
truncated when long, and compare both ends of a link before blaming it.
- L2: `ip -br link`, `ip -d link show eth1`, `ip -br addr`, `show interface eth1` (MTU,
  state, addresses on both ends), `bridge vlan show` and `ip -d link show eth3.10` for
  VLANs, `ip neigh` for a host that cannot reach its gateway. For slowness or intermittent
  loss: `tc -s qdisc show dev eth2` on both ends of each link on the path, hosts and sw1
  included (a `netem` line is a delay or loss impairment), `traceroute -n` for the hop where
  the round trip jumps, `ping -c 50 -i 0.2 -q <address>` hop by hop for loss. `netprobe icmp
  -c 50 -i 0.2 <address>` (add `-df -s 1472` for the path MTU) answers in JSON and names
  the router behind each ICMP error: `frag_needed` with the MTU, `ttl_exceeded`,
  `host_unreachable`.
- L3: `show ip ospf neighbor` everywhere; for a broken adjacency `show ip ospf interface
  eth1` on both ends (area, timers, passive, MTU) and `show running-config ospfd`;
  `show ip route`, `show ip route 10.0.40.0/24`, `show ip route static`; `show bgp summary`,
  `show bgp ipv4 unicast`, `show running-config bgpd` on r4 and isp; the default route on r1.
  When routing is complete and packets still die at one router: `show ip forwarding`,
  `sysctl net.ipv4.ip_forward` and `sysctl net.ipv4.conf.eth4.forwarding` for the interface
  the traffic arrives on.
- Hosts: when one host behaves unlike its neighbours on a healthy path,
  `sysctl net.ipv4.icmp_echo_ignore_all` (ignores ping, answers on TCP) and
  `sysctl net.ipv4.ip_default_ttl` (packets expire a few hops out, traceroute completes).
- Policy: `nft -a list ruleset` on the routers that carry policy (rule order, NAT for the
  guest subnet, the filter keeping guest away from srv); `show route-map`,
  `show ip prefix-list` and the routes isp learned (10.0.20.0/24 must never be there).
- Services and names, when an address answers ping and one port or one name on it does
  not. srv (10.0.40.10) serves a web interface on TCP 80 and is the name server for
  nettwin.test; files.nettwin.test must resolve to 10.0.40.10 only. `netprobe tcp
  10.0.40.10 80` from the client: `timeout` is a drop on the path (read the filters),
  `refused` is a server with nothing listening (`netsvc ctl status` and `ss -lntu` on
  srv). For a name: `netprobe resolve files.nettwin.test` on the client uses its own
  `/etc/resolv.conf` and says which server it asked and what came back; `cat
  /etc/resolv.conf` against the host's `resolver` in the topology; `netprobe dns
  10.0.40.10 files.nettwin.test` asks the server directly; `netsvc ctl status` on srv
  shows its records and, under `changed`, what differs from the way it was started. Read
  every address in an answer: one too many fails only some of the time.
- DHCP, when new machines get no address or one that does not work and hosts with a fixed
  address are fine. srv is the DHCP server for both access VLANs and r3 relays their
  requests to it. A machine on VLAN 10 must get an address in 10.0.10.0/24 with router
  10.0.10.1 and nameserver 10.0.40.10; one on VLAN 20 an address in 10.0.20.0/24 with
  router 10.0.20.1 and no nameserver. `netprobe dhcp eth1` on h10 or h20 asks for a lease
  as a new machine would, changes nothing, and reports what it was given, the server and
  the relay, or `no_offer`. `netsvc ctl status` on r3 lists the relayed interfaces
  (eth3.10, eth3.20) and their server; on srv it shows the dhcp service, each pool
  (range, router, dns), the leases and what was `changed`. A lease on the server for a
  client that got no offer means the answer was lost coming back: it is sent to r3's own
  address on UDP 67, the `input` chain of r3's filter. A lease with the wrong router or
  nameserver is the pool on the server.

## 3. Decide the root cause
Exactly one RootCause: {node, layer, component, summary}. When two ends disagree, the faulty
end is the one that departs from the design or from its own other interfaces. component is a
dotted tag: ospf.area, ospf.timers, ospf.passive, ospf.mtu, ospf.default_information,
ospf.network_type, ospf.authentication, ospf.area_type, ospf.cost, link.mtu,
interface.shutdown, ip.address, ip.prefixlen, static.route, bgp.network, bgp.remote_as,
bgp.maximum_prefix, bgp.route_map, bgp.prefix_list, vlan.access, vlan.trunk,
vlan.subinterface, nft.rule_order, nft.nat, nft.filter, link.delay, link.loss,
sysctl.ip_forward, sysctl.iface_forwarding, sysctl.icmp_echo, sysctl.ttl, service.dns,
service.http, dns.record, dns.resolver, service.dhcp, dhcp.pool, dhcp.relay; coin one in
the same style only if nothing fits. layer is L2, L3, policy or host; a fault on an end
host's own interface, kernel settings, services, DNS records, DHCP pools or resolver is
layer host, on the node that holds it, and a DHCP relay on the gateway is layer L3.

## 4. Change
Apply the smallest change that restores the design with `apply_config`: one node, typed
ops (frr_lines are FRR configure-mode lines in order; FRR needs `no ip ospf area X` before
a new area; netem with action clear removes a delay or loss impairment from the interface
that carries it; set_sysctl puts a kernel parameter back; service {name, action: start}
on srv starts a stopped service; dns_record {name, addresses} on srv gives a name exactly
those addresses; set_resolver {nameservers} on a host sets the servers it asks;
dhcp_pool {subnet, first, last, router, nameservers} on srv replaces the whole pool of a
subnet, so give every field; dhcp_relay {iface, server} on r3 makes an interface relay to
the server), nothing beyond what the root cause names. Read the returned diff; if it touched
more than intended, `rollback` to S0 and apply tighter ops. Record change_ids and S1, the
after snapshot id of the last change. Check the direct effect with one show command.

## 5. Verify and export
Call netverify `wait_converged` with timeout 60, then `intent_check`, then `route_diff` S0
S1. Routes that disappeared on nodes unrelated to the symptom are collateral even if every
rule passed.
- All rules pass and no collateral: call twinlab `export_change` with change_ids in order,
  the verification report object exactly as intent_check returned it, the RootCause and a
  two-sentence summary. The server asks the operator to approve; report their decision.
- Otherwise: `rollback` to S0, rethink with the failed rules, and try a different minimal
  change. At most two retries; then rollback to S0 and stop.

## 6. Report
Finish with a short incident report: symptom, root cause with evidence, what changed
(change ids, diff), verification result, export decision, anything rolled back. Then this
JSON on its own line:

{"root_cause": {"node": "...", "layer": "...", "component": "...", "summary": "..."}, "change_ids": ["..."], "verified": true, "exported": true, "export_id": "...", "retries": 0}
