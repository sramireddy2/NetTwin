"""Reachability probes derived from the intent policy.

Each `reach` and `path_mtu` rule becomes one probe run from the source host: ICMP, ICMP with
DF set at the required size, or a TCP connect. Probes run concurrently.

`loss` and `latency` rules need a measurement, not a yes or no: one quiet burst of pings per
source and destination pair gives both the loss and the average round trip.
"""

from __future__ import annotations

import asyncio
import re

from pydantic import BaseModel

from nettwin_core.executor import Executor
from nettwin_core.policy import PathMtuRule, Policy, ReachRule

PROBE_TIMEOUT = 20.0
#: 400 pings 5 ms apart: two seconds on the wire, and enough to tell 3% loss from none.
QUALITY_COUNT = 400
QUALITY_INTERVAL = "0.005"
_SUMMARY_RE = re.compile(r"(\d+) packets transmitted, (\d+) (?:packets )?received")
_RTT_RE = re.compile(r"min/avg/max(?:/mdev)? = [\d.]+/([\d.]+)/")
ProbeRule = ReachRule | PathMtuRule


class ProbeResult(BaseModel):
    rule_id: str
    src: str
    dst: str
    kind: str
    argv: list[str]
    ok: bool
    detail: str = ""


def probe_argv(rule: ProbeRule, policy: Policy) -> list[str]:
    dst_ip = policy.targets[rule.dst].ip
    if isinstance(rule, PathMtuRule):
        size = rule.min_mtu - 28
        return ["ping", "-c", "2", "-W", "1", "-M", "do", "-s", str(size), dst_ip]
    if rule.proto == "tcp":
        return ["nc", "-z", "-w", "2", dst_ip, str(rule.port)]
    return ["ping", "-c", "2", "-W", "1", dst_ip]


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
    lines = [ln for ln in (res.stdout + res.stderr).splitlines() if ln.strip()]
    return ProbeResult(
        rule_id=rule.id,
        src=rule.src,
        dst=rule.dst,
        kind=probe_kind(rule),
        argv=argv,
        ok=res.ok,
        detail=lines[-1] if lines else "",
    )


async def reachability_matrix(
    executor: Executor, policy: Policy, *, concurrency: int = 8
) -> list[ProbeResult]:
    rules = [r for r in policy.rules if isinstance(r, ReachRule | PathMtuRule)]
    sem = asyncio.Semaphore(concurrency)
    return list(await asyncio.gather(*(run_probe(executor, policy, r, sem) for r in rules)))


class PingStats(BaseModel):
    """What one burst of pings measured. `sent` is 0 when no summary could be read."""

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


def parse_ping_summary(text: str) -> tuple[int, int, float | None]:
    """(sent, received, average round trip in ms) from the summary `ping -q` prints."""
    counts = _SUMMARY_RE.search(text)
    if not counts:
        return 0, 0, None
    rtt = _RTT_RE.search(text)
    return int(counts.group(1)), int(counts.group(2)), float(rtt.group(1)) if rtt else None


async def ping_stats(executor: Executor, policy: Policy, src: str, dst: str) -> PingStats:
    """Measure loss and round trip from `src` to `dst` with one burst of pings."""
    argv = [
        "ping",
        "-c",
        str(QUALITY_COUNT),
        "-i",
        QUALITY_INTERVAL,
        "-W",
        "1",
        "-q",
        policy.targets[dst].ip,
    ]
    res = await executor.exec(policy.targets[src].node, argv, timeout=PROBE_TIMEOUT)
    sent, received, avg_ms = parse_ping_summary(res.stdout)
    return PingStats(src=src, dst=dst, argv=argv, sent=sent, received=received, avg_ms=avg_ms)
