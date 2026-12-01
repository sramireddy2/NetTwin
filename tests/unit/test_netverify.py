"""netverify rules, probes, convergence, attestation and route diff on a scripted twin."""

from __future__ import annotations

import json
from collections.abc import Sequence
from datetime import UTC, datetime
from pathlib import Path

import pytest

from nettwin_core.executor import ExecResult, FakeExecutor
from nettwin_core.models import Attestation, NodeState, Snapshot
from nettwin_core.settings import Settings
from netverify.app import NetVerify, diff_snapshots
from netverify.attest import issue, load_or_create_key, verify
from netverify.executor import ReadOnlyExecutor, ReadOnlyViolation
from netverify.probes import parse_ping_summary
from netverify.rules import selected_next_hops

LAB = Path(__file__).resolve().parents[2] / "lab"


def make_fake(
    *,
    ospf_down: set[tuple[str, str]] = frozenset(),
    bgp_down: bool = False,
    blocked: set[tuple[str, str]] = frozenset(),
    leaked: dict[str, list[str]] | None = None,
    big_dropped: set[tuple[str, str]] = frozenset(),
    next_hops: dict[tuple[str, str], list[str]] | None = None,
    lost: dict[tuple[str, str], int] | None = None,
    rtt_ms: dict[tuple[str, str], float] | None = None,
) -> FakeExecutor:
    """Golden twin unless told otherwise. Guest->srv and inet->guest are always blocked."""
    always_blocked = {("h20", "10.0.40.10"), ("inet", "10.0.20.10")}
    hops = {("r3", "10.0.40.0/24"): ["10.0.23.2"], ("r2", "10.0.10.0/24"): ["10.0.23.1"]}
    hops.update(next_hops or {})

    def fail(node: str, argv: Sequence[str]) -> ExecResult:
        sent = argv[argv.index("-c") + 1]
        summary = f"{sent} packets transmitted, 0 received, 100% packet loss, time 3000ms"
        return ExecResult(node, tuple(argv), 1, summary, "", 0)

    def handler(node: str, argv: Sequence[str]) -> ExecResult | str | None:
        if argv[:2] == ("vtysh", "-c"):
            cmd = argv[2]
            if cmd.startswith("show ip ospf neighbor"):
                iface = cmd.split()[-1]
                return (
                    ""
                    if (node, iface) in ospf_down
                    else f"10.255.0.9 1 Full/- 3.2s 10.0.0.1 {iface}"
                )
            if cmd.startswith("show bgp neighbors"):
                state = "Active" if bgp_down else "Established"
                return json.dumps({"203.0.113.2": {"bgpState": state}})
            if "longer-prefixes" in cmd:
                prefix = cmd.split()[3]
                found = (leaked or {}).get(prefix, [])
                return json.dumps({p: [] for p in found}) if found else "{}"
            if cmd.startswith("show ip route ") and cmd.endswith(" json"):
                prefix = cmd.split()[3]
                entry = {
                    "prefix": prefix,
                    "selected": True,
                    "nexthops": [{"ip": ip, "active": True} for ip in hops.get((node, prefix), [])],
                }
                return json.dumps({prefix: [entry]})
            if cmd == "show running-config":
                return f"hostname {node}\nend\n"
            return ""
        if argv[0] == "ping":
            target = argv[-1]
            if (node, target) in always_blocked | set(blocked):
                return fail(node, argv)
            if "-M" in argv and (node, target) in big_dropped:
                return fail(node, argv)
            if "-q" in argv:
                # The burst that loss and latency rules measure with.
                sent = int(argv[argv.index("-c") + 1])
                received = sent - (lost or {}).get((node, target), 0)
                avg = (rtt_ms or {}).get((node, target), 0.036)
                return (
                    f"{sent} packets transmitted, {received} received, "
                    f"{100 * (sent - received) / sent:g}% packet loss, time 1994ms\n"
                    f"rtt min/avg/max/mdev = 0.007/{avg}/0.272/0.036 ms"
                )
            return "2 packets transmitted, 2 received, 0% packet loss"
        if argv[0] == "nc":
            return ""
        if argv[0] == "ip":
            return "[]"
        if argv[0] in ("nft", "bridge"):
            return ""
        return None

    return FakeExecutor().on(handler)


def make_app(tmp_path: Path, fake: FakeExecutor) -> NetVerify:
    settings = Settings.from_env(
        {
            "NETTWIN_STATE_DIR": str(tmp_path),
            "NETTWIN_TOPOLOGY": str(LAB / "topology.clab.yml"),
            "NETTWIN_POLICY": str(LAB / "policy" / "intent.yaml"),
        }
    )
    return NetVerify.from_settings(settings, executor=fake)


async def test_readonly_executor_refuses_writes_and_stdin() -> None:
    fake = FakeExecutor().on(lambda n, a: "ok")
    ro = ReadOnlyExecutor(fake)
    assert (await ro.exec("r1", ["vtysh", "-c", "show ip route"])).stdout == "ok"
    assert (await ro.exec("r1", ["ip", "-j", "-4", "addr"])).stdout == "ok"
    with pytest.raises(ReadOnlyViolation):
        await ro.exec("r1", ["ip", "link", "set", "dev", "eth1", "mtu", "1400"])
    with pytest.raises(ReadOnlyViolation):
        await ro.exec("r1", ["vtysh", "-c", "configure terminal", "-c", "router ospf"])
    with pytest.raises(ReadOnlyViolation):
        await ro.exec("r1", ["tee", "/tmp/x"], stdin=b"x")
    with pytest.raises(ReadOnlyViolation):
        await ro.exec("r1", ["nft", "-f", "-"])
    assert all(argv[0] in ("vtysh", "ip") for _, argv in fake.calls)


def test_attestation_round_trip_and_tamper(tmp_path: Path) -> None:
    key = load_or_create_key(tmp_path / "attest.key")
    assert load_or_create_key(tmp_path / "attest.key") == key
    att = issue(key, "a" * 64, "b" * 64)
    assert verify(key, att)
    tampered = Attestation(
        snapshot_id="c" * 64, policy_sha256=att.policy_sha256, issued_at=att.issued_at, mac=att.mac
    )
    assert not verify(key, tampered)
    assert not verify(b"other", att)
    stale = Attestation(
        snapshot_id=att.snapshot_id,
        policy_sha256=att.policy_sha256,
        issued_at=datetime(2020, 1, 1, tzinfo=UTC),
        mac=att.mac,
    )
    assert not verify(key, stale)


async def test_intent_check_passes_on_golden_twin(tmp_path: Path) -> None:
    app = make_app(tmp_path, make_fake())
    report = await app.intent_check(interval=0.01)
    assert report.passed, report.failed_rules
    assert report.attestation is not None and verify(app.key, report.attestation)
    assert report.snapshot_id in app.store.ids()
    assert {r.kind for r in report.rules} == {
        "reach",
        "path_mtu",
        "loss",
        "latency",
        "ospf_full",
        "bgp_established",
        "no_route_leak",
        "route_via",
        "no_spof",
    }


@pytest.mark.parametrize(
    ("fault", "expected"),
    [
        ({"ospf_down": {("r1", "eth2")}}, {"ospf-r1-eth2"}),
        ({"bgp_down": True}, {"ebgp-r4-isp"}),
        (
            {"blocked": {("h10", "10.0.40.10")}},
            {"corp-to-srv", "corp-to-srv-mtu", "corp-to-srv-loss", "corp-to-srv-latency"},
        ),
        ({"lost": {("h10", "10.0.40.10"): 12}}, {"corp-to-srv-loss"}),
        ({"lost": {("h10", "10.0.40.10"): 2}}, set()),
        ({"rtt_ms": {("h10", "10.0.40.10"): 150.2}}, {"corp-to-srv-latency"}),
        ({"big_dropped": {("h10", "10.0.40.10")}}, {"corp-to-srv-mtu"}),
        ({"leaked": {"10.0.20.0/24": ["10.0.20.0/24"]}}, {"no-guest-leak"}),
        ({"next_hops": {("r3", "10.0.40.0/24"): ["10.0.13.1"]}}, {"r3-srv-via-r2"}),
        ({"next_hops": {("r2", "10.0.10.0/24"): []}}, {"r2-corp-via-r3"}),
    ],
)
async def test_intent_check_reports_exactly_the_broken_rules(
    tmp_path: Path, fault: dict, expected: set[str]
) -> None:
    app = make_app(tmp_path, make_fake(**fault))
    report = await app.intent_check(interval=0.01, converge_timeout=0.05)
    failed = set(report.failed_rules) - {"converged"}
    assert failed == expected
    assert (report.attestation is None) == bool(expected)


async def test_selected_next_hops_reads_only_the_selected_active_route() -> None:
    table = {
        "10.0.40.0/24": [
            {"selected": False, "nexthops": [{"ip": "192.0.2.1", "active": True}]},
            {
                "selected": True,
                "nexthops": [
                    {"ip": "10.0.23.2", "active": True},
                    {"ip": "10.0.13.1", "active": False},
                    {"blackhole": True, "active": True},
                ],
            },
        ]
    }
    fake = FakeExecutor()
    fake.script("r3", ["vtysh", "-c", "show ip route 10.0.40.0/24 json"], json.dumps(table))
    fake.script("r3", ["vtysh", "-c", "show ip route 10.9.9.0/24 json"], "{}")
    fake.script("r3", ["vtysh", "-c", "show ip route 10.8.8.0/24 json"], "% not json")
    assert await selected_next_hops(fake, "r3", "10.0.40.0/24") == ["10.0.23.2"]
    assert await selected_next_hops(fake, "r3", "10.9.9.0/24") == []
    assert await selected_next_hops(fake, "r3", "10.8.8.0/24") == []


async def test_loss_and_latency_share_one_burst_and_say_what_they_measured(tmp_path: Path) -> None:
    fake = make_fake(lost={("h10", "10.0.40.10"): 11}, rtt_ms={("h10", "10.0.40.10"): 150.2})
    app = make_app(tmp_path, fake)
    report = await app.intent_check(interval=0.01)
    details = {r.rule_id: r.detail for r in report.rules}
    assert details["corp-to-srv-loss"] == "h10 -> srv lost 11 of 400 pings (2.75%), limit 0.5%"
    assert details["corp-to-srv-latency"] == ("h10 -> srv average round trip 150.2 ms, limit 50 ms")
    bursts = [argv for node, argv in fake.calls if argv[0] == "ping" and "-q" in argv]
    assert bursts == [("ping", "-c", "400", "-i", "0.005", "-W", "1", "-q", "10.0.40.10")]


def test_parse_ping_summary_reads_iputils_and_survives_anything_else() -> None:
    lossy = (
        "--- 10.0.40.10 ping statistics ---\n"
        "400 packets transmitted, 389 received, 2.75% packet loss, time 2052ms\n"
        "rtt min/avg/max/mdev = 0.007/0.052/6.151/0.311 ms, pipe 16\n"
    )
    assert parse_ping_summary(lossy) == (400, 389, 0.052)
    dead = "400 packets transmitted, 0 received, +3 errors, 100% packet loss, time 3000ms"
    assert parse_ping_summary(dead) == (400, 0, None)
    assert parse_ping_summary("ping: connect: Network is unreachable") == (0, 0, None)


async def test_wait_converged_reports_missing_and_stability(tmp_path: Path) -> None:
    app = make_app(tmp_path, make_fake(ospf_down={("r2", "eth2")}))
    result = await app.wait_converged(timeout=0.05, interval=0.01)
    assert not result.converged and result.ospf_missing == ["ospf-r2-eth2"]
    healthy = make_app(tmp_path, make_fake())
    result = await healthy.wait_converged(timeout=5, interval=0.01)
    assert result.converged and result.polls >= 2


def test_policy_path_is_confined(tmp_path: Path) -> None:
    app = make_app(tmp_path, make_fake())
    with pytest.raises(ValueError):
        app.resolve_policy(str(LAB / "topology.clab.yml"))
    with pytest.raises(FileNotFoundError):
        app.resolve_policy(str(LAB / "policy" / "missing.yaml"))
    assert app.resolve_policy(None).name == "intent.yaml"


def test_route_diff_lists_added_and_removed_per_node() -> None:
    before = Snapshot.build(
        "t",
        {
            "r1": NodeState(
                routes=[
                    {
                        "dst": "10.0.40.0/24",
                        "gateway": "10.0.12.2",
                        "dev": "eth1",
                        "protocol": "ospf",
                    },
                    {"dst": "default", "gateway": "10.0.14.2", "dev": "eth3", "protocol": "ospf"},
                ]
            ),
            "r2": NodeState(routes=[{"dst": "10.0.10.0/24", "dev": "eth2", "protocol": "ospf"}]),
        },
    )
    after = Snapshot.build(
        "t",
        {
            "r1": NodeState(
                routes=[
                    {
                        "dst": "10.0.40.0/24",
                        "nexthops": [{"gateway": "10.0.12.2"}, {"gateway": "10.0.13.2"}],
                        "protocol": "ospf",
                    }
                ]
            ),
            "r2": NodeState(routes=[{"dst": "10.0.10.0/24", "dev": "eth2", "protocol": "ospf"}]),
        },
    )
    diff = diff_snapshots(before, after)
    assert diff.changed_nodes == 1 and list(diff.nodes) == ["r1"]
    assert diff.nodes["r1"].removed == [
        "10.0.40.0/24 via 10.0.12.2 dev eth1 proto ospf",
        "default via 10.0.14.2 dev eth3 proto ospf",
    ]
    assert diff.nodes["r1"].added == ["10.0.40.0/24 via 10.0.12.2,10.0.13.2 proto ospf"]
