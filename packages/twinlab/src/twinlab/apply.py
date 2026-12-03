"""Apply typed ops to one node and describe what changed."""

from __future__ import annotations

import difflib
from collections.abc import Sequence
from typing import Any

from nettwin_core import sysctl
from nettwin_core.executor import ExecResult, Executor
from nettwin_core.models import NodeState
from nettwin_core.ops import (
    DhcpPool,
    DhcpRelay,
    DnsRecord,
    NftRule,
    Op,
    Service,
    SetResolver,
    steps,
)
from nettwin_core.topology import Node
from twinlab.snapshot import (
    addresses,
    bridge_vlans,
    mtus,
    netems,
    pool_overrides,
    record_overrides,
    relay_overrides,
    stopped_services,
    sysctl_overrides,
    vlan_links,
)

APPLY_TIMEOUT = 30.0
NFT_LIST_TIMEOUT = 10.0

#: nft prints protocol numbers it can resolve by name; compare both sides numerically.
_PROTO_ALIASES = {"icmp": "1", "tcp": "6", "udp": "17", "ospf": "89"}


class ApplyError(RuntimeError):
    def __init__(self, node: str, argv: Sequence[str], detail: str) -> None:
        self.node = node
        self.argv = list(argv)
        self.detail = detail
        super().__init__(f"{node}: {' '.join(argv)} failed: {detail}")


def frr_errors(output: str) -> list[str]:
    """vtysh reports rejected lines with a leading '%' and still exits 0."""
    return [ln.strip() for ln in output.splitlines() if ln.strip().startswith("%")]


def normalise_nft_rule(text: str) -> str:
    """Canonical form for comparing a rule as written with a rule as nft prints it."""
    body = text.split("#", 1)[0]
    tokens = [_PROTO_ALIASES.get(t.strip('"'), t.strip('"')) for t in body.split()]
    return " ".join(tokens)


async def resolve_nft_handle(executor: Executor, node: str, op: NftRule) -> int:
    """Find the handle of the rule whose text matches `op.rule` in its chain."""
    argv = ["nft", "-a", "list", "chain", op.family, op.table, op.chain]
    res = await executor.exec(node, argv, timeout=NFT_LIST_TIMEOUT)
    if not res.ok:
        raise ApplyError(node, argv, res.stderr.strip() or res.stdout.strip() or "exit")
    wanted = normalise_nft_rule(op.rule or "")
    for line in res.stdout.splitlines():
        body, sep, handle = line.rpartition("# handle")
        if sep and normalise_nft_rule(body) == wanted and handle.strip().isdigit():
            return int(handle.strip())
    raise ApplyError(
        node, argv, f"no rule matching {op.rule!r} in {op.family} {op.table} {op.chain}"
    )


def check_node_supports(node: Node, ops: Sequence[Op]) -> None:
    """Refuse an op for something the node does not have.

    A resolver or service op on a node whose resolver or services the twin does not track
    would change state that no snapshot records and no rollback undoes.
    """
    for op in ops:
        if isinstance(op, Service | DnsRecord | DhcpPool | DhcpRelay) and not node.services:
            raise ValueError(
                f"{node.name} runs no services; {op.kind} applies to the node that does"
            )
        if isinstance(op, SetResolver) and not node.resolver:
            raise ValueError(
                f"{node.name} has no resolver configuration in the twin; "
                "set_resolver applies to a host that has one"
            )


async def apply_ops(executor: Executor, node: str, ops: Sequence[Op]) -> list[ExecResult]:
    """Run every op's commands in order; stop at the first failure."""
    results: list[ExecResult] = []
    for op in ops:
        if isinstance(op, NftRule) and op.action == "delete" and op.handle is None:
            op = op.model_copy(update={"handle": await resolve_nft_handle(executor, node, op)})
        for argv, stdin in steps(op):
            res = await executor.exec(node, argv, timeout=APPLY_TIMEOUT, stdin=stdin)
            results.append(res)
            if not res.ok:
                raise ApplyError(node, argv, res.stderr.strip() or res.stdout.strip() or "exit")
            if argv[0] == "vtysh":
                errors = frr_errors(res.stdout + "\n" + res.stderr)
                if errors:
                    raise ApplyError(node, argv, "; ".join(errors))
    return results


def config_diff(before: NodeState, after: NodeState, node: str) -> str:
    return "\n".join(
        difflib.unified_diff(
            before.running_config.splitlines(),
            after.running_config.splitlines(),
            fromfile=f"{node}/frr.conf@before",
            tofile=f"{node}/frr.conf@after",
            lineterm="",
            n=2,
        )
    )


def netem_text(spec: tuple[int, int, float] | None) -> str:
    if spec is None:
        return "none"
    delay, jitter, loss = spec
    parts = []
    if delay:
        parts.append(f"delay {delay}ms" + (f" +/- {jitter}ms" if jitter else ""))
    if loss:
        parts.append(f"loss {loss:g}%")
    return " ".join(parts) or "none"


def record_text(addrs: list[str] | None) -> str:
    """A DNS name's addresses for a diff line. None means the name is as the server started."""
    if addrs is None:
        return "as started"
    return ", ".join(addrs) if addrs else "no record"


_AS_STARTED: Any = object()


def pool_text(pool: Any) -> str:
    """A DHCP pool for a diff line."""
    if pool is _AS_STARTED:
        return "as started"
    if pool is None:
        return "no pool"
    text = f"{pool['range']} router {pool['router']}"
    if pool["dns"]:
        text += f" dns {', '.join(pool['dns'])}"
    return f"{text} lease {pool['lease_s']}s"


def relay_text(server: Any) -> str:
    """A DHCP relay's server for a diff line."""
    if server is _AS_STARTED:
        return "as started"
    return "not relayed" if server is None else f"to {server}"


def resolver_text(state: NodeState) -> str:
    if state.resolver is None:
        return "as deployed"
    return ", ".join(state.resolver.get("nameservers", [])) or "no nameserver"


def kernel_diff(before: NodeState, after: NodeState) -> list[str]:
    lines: list[str] = []
    b_mtu, a_mtu = mtus(before), mtus(after)
    for name in sorted(set(b_mtu) | set(a_mtu)):
        if b_mtu.get(name) != a_mtu.get(name):
            lines.append(f"{name}: mtu {b_mtu.get(name)} -> {a_mtu.get(name)}")
    b_addr, a_addr = addresses(before), addresses(after)
    for name in sorted(set(b_addr) | set(a_addr)):
        if b_addr.get(name) != a_addr.get(name):
            lines.append(f"{name}: addr {b_addr.get(name)} -> {a_addr.get(name)}")
    b_vlan, a_vlan = vlan_links(before), vlan_links(after)
    for name in sorted(set(b_vlan) | set(a_vlan)):
        if b_vlan.get(name) != a_vlan.get(name):
            lines.append(f"{name}: vlan {b_vlan.get(name)} -> {a_vlan.get(name)}")
    b_bv, a_bv = bridge_vlans(before), bridge_vlans(after)
    for port in sorted(set(b_bv) | set(a_bv)):
        if b_bv.get(port) != a_bv.get(port):
            lines.append(
                f"{port}: bridge vlans {sorted(b_bv.get(port, set()))} -> "
                f"{sorted(a_bv.get(port, set()))}"
            )
    b_netem, a_netem = netems(before), netems(after)
    for name in sorted(set(b_netem) | set(a_netem)):
        if b_netem.get(name) != a_netem.get(name):
            was, now = netem_text(b_netem.get(name)), netem_text(a_netem.get(name))
            lines.append(f"{name}: netem {was} -> {now}")
    b_sys, a_sys = sysctl_overrides(before), sysctl_overrides(after)
    for key in sorted(set(b_sys) | set(a_sys)):
        if b_sys.get(key) != a_sys.get(key):
            was, now = b_sys.get(key, sysctl.default(key)), a_sys.get(key, sysctl.default(key))
            lines.append(f"sysctl {key}: {was} -> {now}")
    b_stopped, a_stopped = stopped_services(before), stopped_services(after)
    for name in sorted(b_stopped ^ a_stopped):
        was, now = ("stopped", "running") if name in b_stopped else ("running", "stopped")
        lines.append(f"service {name}: {was} -> {now}")
    b_rec, a_rec = record_overrides(before), record_overrides(after)
    for name in sorted(set(b_rec) | set(a_rec)):
        if b_rec.get(name) != a_rec.get(name):
            lines.append(
                f"dns {name}: {record_text(b_rec.get(name))} -> {record_text(a_rec.get(name))}"
            )
    b_pool, a_pool = pool_overrides(before), pool_overrides(after)
    for subnet in sorted(set(b_pool) | set(a_pool)):
        was, now = b_pool.get(subnet, _AS_STARTED), a_pool.get(subnet, _AS_STARTED)
        if was != now:
            lines.append(f"dhcp pool {subnet}: {pool_text(was)} -> {pool_text(now)}")
    b_relay, a_relay = relay_overrides(before), relay_overrides(after)
    for iface in sorted(set(b_relay) | set(a_relay)):
        was, now = b_relay.get(iface, _AS_STARTED), a_relay.get(iface, _AS_STARTED)
        if was != now:
            lines.append(f"dhcp relay {iface}: {relay_text(was)} -> {relay_text(now)}")
    if before.resolver != after.resolver:
        lines.append(f"resolver: {resolver_text(before)} -> {resolver_text(after)}")
    if (before.nft or "") != (after.nft or ""):
        lines.extend(
            difflib.unified_diff(
                (before.nft or "").splitlines(),
                (after.nft or "").splitlines(),
                fromfile="nft@before",
                tofile="nft@after",
                lineterm="",
                n=1,
            )
        )
    return lines


def describe_change(before: NodeState, after: NodeState, node: str) -> str:
    parts = [
        p for p in (config_diff(before, after, node), "\n".join(kernel_diff(before, after))) if p
    ]
    return "\n".join(parts) if parts else "(no change detected)"
