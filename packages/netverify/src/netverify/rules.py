"""Evaluate every intent rule against the live twin."""

from __future__ import annotations

import json

from nettwin_core.executor import Executor
from nettwin_core.models import RuleResult
from nettwin_core.policy import (
    BgpEstablishedRule,
    LatencyRule,
    LeaseRule,
    LossRule,
    NoRouteLeakRule,
    NoSpofRule,
    OspfFullRule,
    PathMtuRule,
    Policy,
    ReachRule,
    ResolveRule,
    RouteViaRule,
)
from nettwin_core.topology import Topology
from netverify.converge import bgp_established, ospf_full
from netverify.probes import PingStats, ProbeResult, lease, lookup, ping_stats


async def leaked_prefixes(executor: Executor, node: str, prefix: str) -> list[str]:
    res = await executor.exec(node, ["vtysh", "-c", f"show ip route {prefix} longer-prefixes json"])
    text = res.stdout.strip()
    if not res.ok or not text.startswith("{"):
        return []
    try:
        data = json.loads(text)
    except json.JSONDecodeError:
        return []
    return sorted(data) if isinstance(data, dict) else []


async def selected_next_hops(executor: Executor, node: str, prefix: str) -> list[str]:
    """Active next-hop addresses of the route FRR selected for exactly `prefix` on `node`."""
    res = await executor.exec(node, ["vtysh", "-c", f"show ip route {prefix} json"])
    text = res.stdout.strip()
    if not res.ok or not text.startswith("{"):
        return []
    try:
        data = json.loads(text)
    except json.JSONDecodeError:
        return []
    entries = data.get(prefix, []) if isinstance(data, dict) else []
    hops: list[str] = []
    for entry in entries:
        if not isinstance(entry, dict) or not entry.get("selected"):
            continue
        for hop in entry.get("nexthops", []):
            if isinstance(hop, dict) and hop.get("active") and hop.get("ip"):
                hops.append(str(hop["ip"]))
    return sorted(set(hops))


async def evaluate(
    executor: Executor, topology: Topology, policy: Policy, probes: list[ProbeResult]
) -> list[RuleResult]:
    by_id = {p.rule_id: p for p in probes}
    results: list[RuleResult] = []
    measured: dict[tuple[str, str], PingStats] = {}

    async def quality(src: str, dst: str) -> PingStats:
        # A loss rule and a latency rule for the same pair share one burst of pings.
        if (src, dst) not in measured:
            measured[(src, dst)] = await ping_stats(executor, policy, src, dst)
        return measured[(src, dst)]

    for rule in policy.rules:
        if isinstance(rule, ReachRule):
            probe = by_id[rule.id]
            passed = probe.ok == (rule.expect == "allow")
            state = "reachable" if probe.ok else "unreachable"
            detail = f"{rule.src} -> {rule.dst} ({probe.kind}) {state}, expected {rule.expect}"
        elif isinstance(rule, PathMtuRule):
            probe = by_id[rule.id]
            passed = probe.ok
            state = "passed" if probe.ok else "dropped"
            detail = f"{rule.src} -> {rule.dst} {rule.min_mtu}-byte DF probe {state}"
        elif isinstance(rule, LossRule):
            stats = await quality(rule.src, rule.dst)
            passed = stats.sent > 0 and stats.loss_pct <= rule.max_loss_pct
            detail = (
                f"{rule.src} -> {rule.dst} lost {stats.lost} of {stats.sent} pings "
                f"({stats.loss_pct:.2f}%), limit {rule.max_loss_pct:g}%"
                if stats.sent
                else f"{rule.src} -> {rule.dst} loss could not be measured"
            )
        elif isinstance(rule, LatencyRule):
            stats = await quality(rule.src, rule.dst)
            passed = stats.avg_ms is not None and stats.avg_ms <= rule.max_avg_ms
            detail = (
                f"{rule.src} -> {rule.dst} average round trip {stats.avg_ms:.1f} ms, "
                f"limit {rule.max_avg_ms:g} ms"
                if stats.avg_ms is not None
                else f"{rule.src} -> {rule.dst} no replies to time"
            )
        elif isinstance(rule, ResolveRule):
            found = await lookup(executor, policy, rule)
            passed = found.measured is not None and found.answers == rule.expect
            detail = (
                f"{rule.src} resolves {rule.name}: {found.detail or 'the lookup did not run'}, "
                f"expected {', '.join(rule.expect)}"
            )
        elif isinstance(rule, LeaseRule):
            given = await lease(executor, policy, rule)
            passed = (
                given.acked
                and given.subnet == rule.subnet
                and given.router == rule.router
                and (rule.nameservers is None or given.nameservers == rule.nameservers)
            )
            wanted = f"{rule.subnet}, router {rule.router}"
            if rule.nameservers is not None:
                wanted += f", nameservers {', '.join(rule.nameservers) or 'none'}"
            detail = (
                f"{rule.src} asks for a lease on {rule.iface}: "
                f"{given.detail or 'the probe did not run'}, expected {wanted}"
            )
        elif isinstance(rule, OspfFullRule):
            passed = await ospf_full(executor, rule.node, rule.iface)
            detail = f"{rule.node} {rule.iface} OSPF neighbour {'Full' if passed else 'not Full'}"
        elif isinstance(rule, BgpEstablishedRule):
            passed = await bgp_established(executor, rule.node, rule.peer)
            state = "Established" if passed else "not Established"
            detail = f"{rule.node} BGP session to {rule.peer} {state}"
        elif isinstance(rule, NoRouteLeakRule):
            leaked: list[str] = []
            for prefix in rule.prefixes:
                leaked.extend(await leaked_prefixes(executor, rule.node, prefix))
            passed = not leaked
            detail = (
                f"{rule.node} routes {', '.join(leaked)}"
                if leaked
                else f"{rule.node} has no route inside {', '.join(rule.prefixes)}"
            )
        elif isinstance(rule, RouteViaRule):
            hops = await selected_next_hops(executor, rule.node, rule.prefix)
            passed = rule.via in hops
            seen = ", ".join(hops) if hops else "no next hop"
            detail = f"{rule.node} routes {rule.prefix} via {seen}, expected {rule.via}"
        elif isinstance(rule, NoSpofRule):
            partitions = topology.single_link_partitions(rule.nodes)
            passed = not partitions
            detail = (
                "single link failure partitions the set: "
                + "; ".join(link.label() for link in partitions)
                if partitions
                else "no single link failure partitions " + ", ".join(rule.nodes)
            )
        else:  # pragma: no cover - the union is closed
            raise TypeError(f"unknown rule kind {rule.kind!r}")
        results.append(RuleResult(rule_id=rule.id, kind=rule.kind, passed=passed, detail=detail))
    return results
