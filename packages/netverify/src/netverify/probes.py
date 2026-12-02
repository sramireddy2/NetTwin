"""Reachability probes derived from the intent policy.

Each `reach` and `path_mtu` rule becomes one probe run from the source host: ICMP, ICMP with
DF set at the required size, or a TCP connect. Probes run concurrently.

`loss` and `latency` rules need a measurement, not a yes or no: one burst of echo requests
per source and destination pair gives both the loss and the average round trip.

Every probe is `netprobe`, the twin's own tool (lab/netkit). It answers with one line of
JSON, so nothing here reads meaning out of text meant for people, and it reports what the
network said about a lost packet: which router answered, and with what.
"""

from __future__ import annotations

import asyncio
import json
from typing import Any

from pydantic import BaseModel

from nettwin_core.executor import Executor
from nettwin_core.policy import PathMtuRule, Policy, ReachRule

PROBE_TIMEOUT = 20.0
#: 400 echo requests 5 ms apart: two seconds on the wire, enough to tell 3% loss from none.
QUALITY_COUNT = 400
QUALITY_INTERVAL = "0.005"
ProbeRule = ReachRule | PathMtuRule


class ProbeResult(BaseModel):
    rule_id: str
    src: str
    dst: str
    kind: str
    argv: list[str]
    ok: bool
    detail: str = ""
    #: What netprobe measured, as it reported it; None when its output was not JSON.
    measured: dict[str, Any] | None = None


def probe_argv(rule: ProbeRule, policy: Policy) -> list[str]:
    dst_ip = policy.targets[rule.dst].ip
    if isinstance(rule, PathMtuRule):
        size = rule.min_mtu - 28
        return ["netprobe", "icmp", "-c", "2", "-W", "1", "-df", "-s", str(size), dst_ip]
    if rule.proto == "tcp":
        return ["netprobe", "tcp", "-W", "2", dst_ip, str(rule.port)]
    return ["netprobe", "icmp", "-c", "2", "-W", "1", dst_ip]


def probe_kind(rule: ProbeRule) -> str:
    if isinstance(rule, PathMtuRule):
        return "path_mtu"
    return "tcp" if rule.proto == "tcp" else "icmp"


async def run_probe(
    executor: Executor, policy: Policy, rule: ProbeRule, sem: asyncio.Semaphore
) -> ProbeResult:
    src_node = policy.targets[rule.src].node
    argv = probe_argv(rule, policy)
    async with sem:
        res = await executor.exec(src_node, argv, timeout=PROBE_TIMEOUT)
    measured = parse_netprobe(res.stdout)
    lines = [ln for ln in (res.stdout + res.stderr).splitlines() if ln.strip()]
    return ProbeResult(
        rule_id=rule.id,
        src=rule.src,
        dst=rule.dst,
        kind=probe_kind(rule),
        argv=argv,
        # netprobe exits 0 only when the target answered; output that is not its JSON means
        # the probe itself did not run, which is never a pass.
        ok=res.ok and measured is not None,
        detail=describe(measured) if measured is not None else (lines[-1] if lines else ""),
        measured=measured,
    )


async def reachability_matrix(
    executor: Executor, policy: Policy, *, concurrency: int = 8
) -> list[ProbeResult]:
    rules = [r for r in policy.rules if isinstance(r, ReachRule | PathMtuRule)]
    sem = asyncio.Semaphore(concurrency)
    return list(await asyncio.gather(*(run_probe(executor, policy, r, sem) for r in rules)))


def parse_netprobe(stdout: str) -> dict[str, Any] | None:
    """The JSON object netprobe printed, or None for anything else."""
    try:
        data = json.loads(stdout)
    except json.JSONDecodeError:
        return None
    return data if isinstance(data, dict) else None


def describe(measured: dict[str, Any]) -> str:
    """One line of evidence from a netprobe result, for a rule's detail."""
    if "open" in measured:
        if measured.get("open"):
            return f"port {measured.get('port')} open, connected in {measured.get('connect_ms')} ms"
        return f"port {measured.get('port')} not open: {measured.get('error', 'no answer')}"
    parts = [f"{measured.get('received', 0)} of {measured.get('sent', 0)} answered"]
    rtt = measured.get("rtt_ms")
    if isinstance(rtt, dict):
        parts.append(f"avg {rtt.get('avg')} ms")
    for err in measured.get("errors") or []:
        mtu = f" mtu {err['mtu']}" if err.get("mtu") else ""
        parts.append(f"{err.get('kind')}{mtu} from {err.get('from')}")
    for err in measured.get("send_errors") or []:
        parts.append(f"not sent: {err.get('kind')}")
    return ", ".join(parts)


class PingStats(BaseModel):
    """What one burst of echo requests measured. `sent` is 0 when the probe did not run."""

    src: str
    dst: str
    argv: list[str]
    sent: int = 0
    received: int = 0
    avg_ms: float | None = None

    @property
    def lost(self) -> int:
        return self.sent - self.received

    @property
    def loss_pct(self) -> float:
        return 100.0 * self.lost / self.sent if self.sent else 100.0


async def ping_stats(executor: Executor, policy: Policy, src: str, dst: str) -> PingStats:
    """Measure loss and round trip from `src` to `dst` with one burst of echo requests."""
    argv = [
        "netprobe",
        "icmp",
        "-c",
        str(QUALITY_COUNT),
        "-i",
        QUALITY_INTERVAL,
        "-W",
        "1",
        policy.targets[dst].ip,
    ]
    res = await executor.exec(policy.targets[src].node, argv, timeout=PROBE_TIMEOUT)
    measured = parse_netprobe(res.stdout) or {}
    rtt = measured.get("rtt_ms")
    return PingStats(
        src=src,
        dst=dst,
        argv=argv,
        sent=int(measured.get("sent", 0)),
        received=int(measured.get("received", 0)),
        avg_ms=float(rtt["avg"]) if isinstance(rtt, dict) and "avg" in rtt else None,
    )
