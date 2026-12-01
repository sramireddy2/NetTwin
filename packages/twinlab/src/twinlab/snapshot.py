"""Restore the twin to a snapshot.

Capture, normalisation and the store live in :mod:`nettwin_core.snapshot` so netverify can
read snapshots without importing twinlab. This module owns the mutating half: computing and
running the minimal set of commands that brings a node back to a stored state.
"""

from __future__ import annotations

import asyncio
from collections.abc import Iterable
from dataclasses import dataclass, field

from nettwin_core import sysctl
from nettwin_core.executor import Executor
from nettwin_core.models import NodeState, Snapshot
from nettwin_core.ops import netem_args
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
    netems,
    normalise_addrs,
    normalise_bridge_vlans,
    normalise_links,
    normalise_qdiscs,
    normalise_routes,
    normalise_running_config,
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
    "netems",
    "normalise_addrs",
    "normalise_bridge_vlans",
    "normalise_links",
    "normalise_qdiscs",
    "normalise_routes",
    "normalise_running_config",
    "sysctl_overrides",
    "vlan_links",
    "RESTORE_PATH",
    "FRR_RELOAD",
    "Command",
    "RestorePlan",
    "plan_frr_restore",
    "plan_kernel_restore",
    "plan_netem_restore",
    "plan_restore",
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

    @property
    def empty(self) -> bool:
        return not self.frr and not self.kernel

    def argv(self) -> list[list[str]]:
        return [c.argv for c in (*self.frr, *self.kernel)]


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


def plan_restore(current: NodeState, target: NodeState, node: Node) -> RestorePlan:
    plan = RestorePlan()
    if node.role in ROUTER_ROLES:
        plan.frr = plan_frr_restore(current, target)
    plan.kernel = plan_kernel_restore(current, target)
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
        for cmd in (*plan.frr, *plan.kernel):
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
