"""Restore the twin to a snapshot.

Capture, normalisation and the store live in :mod:`nettwin_core.snapshot` so netverify can
read snapshots without importing twinlab. This module owns the mutating half: computing and
running the minimal set of commands that brings a node back to a stored state.
"""

from __future__ import annotations

import asyncio
from collections.abc import Iterable
from dataclasses import dataclass, field
from typing import Any

from nettwin_core import sysctl
from nettwin_core.executor import Executor
from nettwin_core.models import NodeState, Snapshot
from nettwin_core.ops import RESOLV_CONF, netem_args, pool_words, resolv_conf
from nettwin_core.snapshot import (
    MGMT_IFACES,
    ROUTER_ROLES,
    SWITCH_ROLES,
    SnapshotError,
    SnapshotStore,
    addresses,
    bridge_devices,
    bridge_vlans,
    capture,
    capture_node,
    mtus,
    nameservers,
    netems,
    normalise_addrs,
    normalise_bridge_vlans,
    normalise_links,
    normalise_qdiscs,
    normalise_routes,
    normalise_running_config,
    pool_overrides,
    record_overrides,
    relay_overrides,
    stopped_services,
    sysctl_overrides,
    vlan_links,
)
from nettwin_core.topology import Node, Topology

RESTORE_PATH = "/tmp/nettwin-restore.conf"
FRR_RELOAD = "/usr/lib/frr/frr-reload.py"

__all__ = [
    "MGMT_IFACES",
    "ROUTER_ROLES",
    "SWITCH_ROLES",
    "SnapshotError",
    "SnapshotStore",
    "addresses",
    "bridge_devices",
    "bridge_vlans",
    "capture",
    "capture_node",
    "mtus",
    "nameservers",
    "netems",
    "normalise_addrs",
    "normalise_bridge_vlans",
    "normalise_links",
    "normalise_qdiscs",
    "normalise_routes",
    "normalise_running_config",
    "pool_overrides",
    "record_overrides",
    "relay_overrides",
    "stopped_services",
    "sysctl_overrides",
    "vlan_links",
    "RESTORE_PATH",
    "FRR_RELOAD",
    "Command",
    "RestorePlan",
    "plan_frr_restore",
    "plan_kernel_restore",
    "plan_netem_restore",
    "plan_resolver_restore",
    "plan_restore",
    "plan_service_restore",
    "plan_sysctl_restore",
    "restore",
]


# --- restore --------------------------------------------------------------------------------


@dataclass(frozen=True)
class Command:
    argv: list[str]
    stdin: bytes | None = None


@dataclass
class RestorePlan:
    frr: list[Command] = field(default_factory=list)
    kernel: list[Command] = field(default_factory=list)
    services: list[Command] = field(default_factory=list)

    @property
    def commands(self) -> tuple[Command, ...]:
        return (*self.frr, *self.kernel, *self.services)

    @property
    def empty(self) -> bool:
        return not self.commands

    def argv(self) -> list[list[str]]:
        return [c.argv for c in self.commands]


def plan_frr_restore(current: NodeState, target: NodeState) -> list[Command]:
    if (current.running_config or "") == (target.running_config or ""):
        return []
    return [
        Command(["tee", RESTORE_PATH], stdin=(target.running_config + "\n").encode()),
        Command([FRR_RELOAD, "--reload", RESTORE_PATH]),
    ]


def plan_netem_restore(
    current: NodeState, target: NodeState, *, gone: set[str], recreated: set[str]
) -> list[Command]:
    """Put the impairment of every interface back.

    `gone` interfaces were deleted earlier in the plan and took their impairment with them;
    `recreated` ones came back clean.
    """
    cmds: list[Command] = []
    cur, tgt = netems(current), netems(target)
    for dev in sorted(set(cur) | set(tgt)):
        if dev in gone and dev not in recreated:
            continue
        have = None if dev in recreated else cur.get(dev)
        want = tgt.get(dev)
        if have == want:
            continue
        if want is None:
            cmds.append(Command(["tc", "qdisc", "del", "dev", dev, "root"]))
            continue
        args = netem_args(*want)
        cmds.append(Command(["tc", "qdisc", "replace", "dev", dev, "root", "netem", *args]))
    return cmds


def plan_sysctl_restore(
    current: NodeState, target: NodeState, *, gone: set[str], recreated: set[str]
) -> list[Command]:
    """Set every tracked kernel parameter that differs back to the value in `target`.

    Writing net.ipv4.ip_forward makes the kernel copy the new value onto the `forwarding`
    flag of every interface, so that key goes first and the per-interface keys are compared
    against what it leaves behind, not against what was captured.
    """
    cmds: list[Command] = []
    cur, tgt = sysctl_overrides(current), sysctl_overrides(target)
    keys = sorted(set(cur) | set(tgt))

    def write(key: str, value: str) -> None:
        cmds.append(Command(["sysctl", "-w", f"{sysctl.proc_path(key)}={value}"]))

    after_forward: str | None = None
    for key in keys:
        if sysctl.split_iface_key(key) is not None:
            continue
        want, have = tgt.get(key, sysctl.default(key)), cur.get(key, sysctl.default(key))
        if want != have:
            write(key, want)
            if key == "net.ipv4.ip_forward":
                after_forward = want
    for key in keys:
        parts = sysctl.split_iface_key(key)
        if parts is None:
            continue
        iface, leaf = parts
        if iface in gone and iface not in recreated:
            continue
        want, have = tgt.get(key, sysctl.default(key)), cur.get(key, sysctl.default(key))
        if iface in recreated:
            have = sysctl.default(key)
        if leaf == "forwarding" and after_forward is not None:
            have = after_forward
        if want != have:
            write(key, want)
    return cmds


def plan_kernel_restore(
    current: NodeState, target: NodeState, *, protect: Iterable[str] = MGMT_IFACES
) -> list[Command]:
    protected = set(protect)
    cmds: list[Command] = []

    cur_vlans, tgt_vlans = vlan_links(current), vlan_links(target)
    for name, spec in sorted(cur_vlans.items()):
        if tgt_vlans.get(name) != spec:
            cmds.append(Command(["ip", "link", "del", "dev", name]))
    recreated: set[str] = set()
    for name, (parent, vid) in sorted(tgt_vlans.items()):
        if cur_vlans.get(name) != (parent, vid):
            cmds.append(
                Command(
                    [
                        "ip",
                        "link",
                        "add",
                        "link",
                        parent,
                        "name",
                        name,
                        "type",
                        "vlan",
                        "id",
                        str(vid),
                    ]
                )
            )
            cmds.append(Command(["ip", "link", "set", "dev", name, "up"]))
            recreated.add(name)

    cur_mtu, tgt_mtu = mtus(current), mtus(target)
    for name, mtu in sorted(tgt_mtu.items()):
        if name in protected:
            continue
        if name in recreated or cur_mtu.get(name) != mtu:
            cmds.append(Command(["ip", "link", "set", "dev", name, "mtu", str(mtu)]))

    cur_addr, tgt_addr = addresses(current), addresses(target)
    for name in sorted(set(cur_addr) | set(tgt_addr)):
        if name in protected:
            continue
        want = tgt_addr.get(name, [])
        have = [] if name in recreated else cur_addr.get(name, [])
        if want == have:
            continue
        if have:
            flush = ["ip", "-4", "addr", "flush", "dev", name]
            if name == "lo":
                flush += ["scope", "global"]
            cmds.append(Command(flush))
        for addr in want:
            cmds.append(Command(["ip", "addr", "add", addr, "dev", name]))

    if target.bridge_vlans is not None:
        cur_bv, tgt_bv = bridge_vlans(current), bridge_vlans(target)
        bridges = bridge_devices(target)
        for port in sorted(set(cur_bv) | set(tgt_bv)):
            self_flag = ["self"] if port in bridges else []
            have, want = cur_bv.get(port, set()), tgt_bv.get(port, set())
            for vid, _, _ in sorted(have - want):
                cmds.append(
                    Command(["bridge", "vlan", "del", "dev", port, "vid", str(vid), *self_flag])
                )
            for vid, pvid, untagged in sorted(want - have):
                argv = ["bridge", "vlan", "add", "dev", port, "vid", str(vid)]
                if pvid:
                    argv.append("pvid")
                if untagged:
                    argv.append("untagged")
                cmds.append(Command([*argv, *self_flag]))

    gone = {name for name, spec in cur_vlans.items() if tgt_vlans.get(name) != spec}
    cmds += plan_sysctl_restore(current, target, gone=gone, recreated=recreated)
    cmds += plan_netem_restore(current, target, gone=gone, recreated=recreated)

    if (current.nft or "") != (target.nft or ""):
        ruleset = "flush ruleset\n" + (target.nft or "") + "\n"
        cmds.append(Command(["nft", "-f", "-"], stdin=ruleset.encode()))
    return cmds


_ABSENT: Any = object()


def plan_service_restore(current: NodeState, target: NodeState) -> list[Command]:
    """Start and stop services and set DNS records, DHCP pools and relays until the node
    reports what `target` did.

    Something that differs now and did not in `target` goes back to what the server was
    started with; only the server knows what that was, so it is asked to reset it.
    """
    cmds: list[Command] = []
    cur_stopped, tgt_stopped = stopped_services(current), stopped_services(target)
    for name in sorted(cur_stopped - tgt_stopped):
        cmds.append(Command(["netsvc", "ctl", "start", name]))
    for name in sorted(tgt_stopped - cur_stopped):
        cmds.append(Command(["netsvc", "ctl", "stop", name]))
    cur_records, tgt_records = record_overrides(current), record_overrides(target)
    for name in sorted(set(cur_records) | set(tgt_records)):
        if cur_records.get(name) == tgt_records.get(name):
            continue
        if name not in tgt_records:
            cmds.append(Command(["netsvc", "ctl", "record", "reset", name]))
        elif tgt_records[name]:
            cmds.append(Command(["netsvc", "ctl", "record", "set", name, *tgt_records[name]]))
        else:
            cmds.append(Command(["netsvc", "ctl", "record", "del", name]))
    cur_pools, tgt_pools = pool_overrides(current), pool_overrides(target)
    for subnet in sorted(set(cur_pools) | set(tgt_pools)):
        want = tgt_pools.get(subnet, _ABSENT)
        if cur_pools.get(subnet, _ABSENT) == want:
            continue
        if want is _ABSENT:
            cmds.append(Command(["netsvc", "ctl", "pool", "reset", subnet]))
        elif want is None:
            cmds.append(Command(["netsvc", "ctl", "pool", "del", subnet]))
        else:
            words = pool_words(want["range"], want["router"], want["dns"], want["lease_s"])
            cmds.append(Command(["netsvc", "ctl", "pool", "set", subnet, *words]))
    cur_relays, tgt_relays = relay_overrides(current), relay_overrides(target)
    for iface in sorted(set(cur_relays) | set(tgt_relays)):
        server = tgt_relays.get(iface, _ABSENT)
        if cur_relays.get(iface, _ABSENT) == server:
            continue
        if server is _ABSENT:
            cmds.append(Command(["netsvc", "ctl", "relay", "reset", iface]))
        elif server is None:
            cmds.append(Command(["netsvc", "ctl", "relay", "del", iface]))
        else:
            cmds.append(Command(["netsvc", "ctl", "relay", "set", iface, server]))
    return cmds


def plan_resolver_restore(current: NodeState, target: NodeState, node: Node) -> list[Command]:
    """Rewrite the host's resolv.conf when its nameservers are not the ones in `target`."""
    want = nameservers(target, node.resolver)
    if nameservers(current, node.resolver) == want:
        return []
    return [Command(["tee", RESOLV_CONF], stdin=resolv_conf(want).encode())]


def plan_restore(current: NodeState, target: NodeState, node: Node) -> RestorePlan:
    plan = RestorePlan()
    if node.role in ROUTER_ROLES:
        plan.frr = plan_frr_restore(current, target)
    plan.kernel = plan_kernel_restore(current, target)
    if node.services:
        plan.services += plan_service_restore(current, target)
    if node.resolver:
        plan.services += plan_resolver_restore(current, target, node)
    return plan


async def restore(
    executor: Executor, topology: Topology, target: Snapshot, current: Snapshot
) -> dict[str, list[list[str]]]:
    """Bring every node from `current` to `target`. Returns the commands run per changed node."""

    async def one(node: Node) -> tuple[str, list[list[str]]]:
        cur = current.nodes.get(node.name, NodeState())
        tgt = target.nodes.get(node.name)
        if tgt is None:
            return node.name, []
        plan = plan_restore(cur, tgt, node)
        for cmd in plan.commands:
            res = await executor.exec(node.name, cmd.argv, timeout=60, stdin=cmd.stdin)
            if not res.ok:
                detail = res.stderr or res.stdout
                raise SnapshotError(
                    f"{node.name}: restore step {' '.join(cmd.argv)} failed: {detail}"
                )
        return node.name, plan.argv()

    results = await asyncio.gather(*(one(n) for n in topology.nodes.values()))
    await flush_route_caches(executor, topology)
    return {name: cmds for name, cmds in results if cmds}


FLUSH_ROUTE_CACHE = ["ip", "route", "flush", "cache"]


async def flush_route_caches(executor: Executor, topology: Topology) -> None:
    """Drop cached path MTUs on every node.

    A router that forwards a DF packet out a smaller-MTU link sends ICMP "fragmentation
    needed" and the source host caches that path MTU for ten minutes. After the twin is
    changed or restored that cache is stale and would make a correct fix look broken to the
    verifier, so every mutation ends by flushing it. Failures are ignored: the cache is
    advisory and a node without the feature has nothing to flush.
    """
    await asyncio.gather(
        *(executor.exec(node, FLUSH_ROUTE_CACHE, timeout=10) for node in topology.nodes),
        return_exceptions=True,
    )
