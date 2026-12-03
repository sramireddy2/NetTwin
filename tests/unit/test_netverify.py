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
from netverify.probes import describe, describe_lease, describe_lookup, parse_netprobe
from netverify.rules import selected_next_hops

LAB = Path(__file__).resolve().parents[2] / "lab"


#: `netprobe resolve files.nettwin.test` on a host of the golden twin.
RESOLVED = {
    "name": "files.nettwin.test",
    "nameservers": ["10.0.40.10"],
    "server": "10.0.40.10",
    "rcode": "NOERROR",
    "answers": ["10.0.40.10"],
    "rtt_ms": 0.21,
}
NXDOMAIN = {**RESOLVED, "rcode": "NXDOMAIN", "answers": []}
UNANSWERED = {
    "name": "files.nettwin.test",
    "nameservers": ["10.0.40.53"],
    "failed": [{"server": "10.0.40.53", "error": "timeout"}],
    "error": "no_answer",
}
#: `netprobe dhcp eth1` on the two access hosts of the golden twin.
CORP_LEASE = {
    "iface": "eth1",
    "mac": "aa:c1:ab:59:28:18",
    "acked": True,
    "address": "10.0.10.100",
    "netmask": "255.255.255.0",
    "subnet": "10.0.10.0/24",
    "router": "10.0.10.1",
    "nameservers": ["10.0.40.10"],
    "lease_s": 3600,
    "server": "10.0.40.10",
    "relay": "10.0.10.1",
    "rtt_ms": 2.3,
}
GUEST_LEASE = {
    "iface": "eth1",
    "mac": "aa:c1:ab:e6:cc:84",
    "acked": True,
    "address": "10.0.20.100",
    "netmask": "255.255.255.0",
    "subnet": "10.0.20.0/24",
    "router": "10.0.20.1",
    "lease_s": 3600,
    "server": "10.0.40.10",
    "relay": "10.0.20.1",
    "rtt_ms": 2.5,
}
NO_OFFER = {"iface": "eth1", "mac": "aa:c1:ab:59:28:18", "acked": False, "error": "no_offer"}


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
    lookups: dict[str, dict | str] | None = None,
    leases: dict[str, dict | str] | None = None,
) -> FakeExecutor:
    """Golden twin unless told otherwise. Guest->srv and inet->guest are always blocked."""
    always_blocked = {("h20", "10.0.40.10"), ("inet", "10.0.20.10")}
    hops = {("r3", "10.0.40.0/24"): ["10.0.23.2"], ("r2", "10.0.10.0/24"): ["10.0.23.1"]}
    hops.update(next_hops or {})

    def icmp(node: str, argv: Sequence[str]) -> ExecResult:
        """What netprobe icmp prints for this burst: one JSON object, exit 0 if answered."""
        target = argv[-1]
        sent = int(argv[argv.index("-c") + 1])
        down = (node, target) in always_blocked | set(blocked)
        too_big = "-df" in argv and (node, target) in big_dropped
        # Simulated loss only shows in the 400-packet burst, as a few percent would.
        dropped = (lost or {}).get((node, target), 0) if sent >= 100 else 0
        received = 0 if down or too_big else sent - dropped
        result: dict = {"target": target, "sent": sent, "received": received}
        result["lost"] = sent - received
        result["loss_pct"] = round(100 * (sent - received) / sent, 2)
        if received:
            avg = (rtt_ms or {}).get((node, target), 0.036)
            result["rtt_ms"] = {"min": 0.007, "avg": avg, "max": 0.272, "p95": 0.1, "jitter": 0.01}
        if too_big:
            result["errors"] = [
                {"from": "10.0.23.2", "kind": "frag_needed", "mtu": 1400, "count": sent}
            ]
        return ExecResult(node, tuple(argv), 0 if received else 1, json.dumps(result), "", 0)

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
        if argv[:2] == ("netprobe", "icmp"):
            return icmp(node, argv)
        if argv[:2] == ("netprobe", "tcp"):
            return json.dumps({"target": argv[-2], "port": int(argv[-1]), "open": True})
        if argv[:2] == ("netprobe", "resolve"):
            # What netprobe resolve prints: the golden answer unless this host is given another.
            result = (lookups or {}).get(node, RESOLVED)
            if isinstance(result, str):
                return ExecResult(node, tuple(argv), 2, "", result, 0)
            ok = result.get("rcode") == "NOERROR" and result.get("answers")
            return ExecResult(node, tuple(argv), 0 if ok else 1, json.dumps(result), "", 0)
        if argv[:2] == ("netprobe", "dhcp"):
            # What netprobe dhcp prints: the golden lease unless this host is given another.
            result = (leases or {}).get(node, {"h10": CORP_LEASE, "h20": GUEST_LEASE}[node])
            if isinstance(result, str):
                return ExecResult(node, tuple(argv), 2, "", result, 0)
            code = 0 if result.get("acked") else 1
            return ExecResult(node, tuple(argv), code, json.dumps(result), "", 0)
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
        "resolve",
        "lease",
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
        ({"lookups": {"h10": NXDOMAIN}}, {"corp-resolves-files"}),
        ({"lookups": {"h10": UNANSWERED}}, {"corp-resolves-files"}),
        (
            {"lookups": {"inet": {**RESOLVED, "answers": ["10.0.40.11"]}}},
            {"partner-resolves-files"},
        ),
        (
            {
                "lookups": dict.fromkeys(
                    ("h10", "inet"), {**RESOLVED, "answers": ["10.0.40.11", "10.0.40.10"]}
                )
            },
            {"corp-resolves-files", "partner-resolves-files"},
        ),
        ({"lookups": {"h10": "sh: netprobe: not found"}}, {"corp-resolves-files"}),
        ({"leases": {"h10": NO_OFFER}}, {"corp-gets-lease"}),
        ({"leases": {"h10": NO_OFFER, "h20": NO_OFFER}}, {"corp-gets-lease", "guest-gets-lease"}),
        ({"leases": {"h10": {**CORP_LEASE, "router": "10.0.10.254"}}}, {"corp-gets-lease"}),
        ({"leases": {"h10": {**CORP_LEASE, "nameservers": ["10.0.40.53"]}}}, {"corp-gets-lease"}),
        # Two nameservers where one is expected, and the right one where none is.
        (
            {"leases": {"h10": {**CORP_LEASE, "nameservers": ["10.0.40.10", "10.0.40.53"]}}},
            {"corp-gets-lease"},
        ),
        ({"leases": {"h20": {**GUEST_LEASE, "nameservers": ["10.0.40.10"]}}}, {"guest-gets-lease"}),
        # A lease from the other VLAN's pool, and a mask that makes another network of it.
        ({"leases": {"h20": {**CORP_LEASE}}}, {"guest-gets-lease"}),
        ({"leases": {"h10": {**CORP_LEASE, "subnet": "10.0.10.0/25"}}}, {"corp-gets-lease"}),
        # An offer that was never confirmed is not a lease, however right it looks.
        (
            {"leases": {"h10": {**CORP_LEASE, "acked": False, "error": "no_ack"}}},
            {"corp-gets-lease"},
        ),
        ({"leases": {"h10": "netprobe: dhcp: no interface eth1"}}, {"corp-gets-lease"}),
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
    bursts = [argv for node, argv in fake.calls if "400" in argv]
    assert bursts == [("netprobe", "icmp", "-c", "400", "-i", "0.005", "-W", "1", "10.0.40.10")]


async def test_probes_carry_what_netprobe_measured_and_say_it_in_one_line(
    tmp_path: Path,
) -> None:
    app = make_app(tmp_path, make_fake(big_dropped={("h10", "10.0.40.10")}))
    probes = {p.rule_id: p for p in await app.reachability()}
    assert probes["corp-to-srv"].ok
    assert probes["corp-to-srv"].argv == ["netprobe", "icmp", "-c", "2", "-W", "1", "10.0.40.10"]
    assert probes["corp-to-srv"].detail == "2 of 2 answered, avg 0.036 ms"
    big = probes["corp-to-srv-mtu"]
    assert not big.ok and big.argv[2:8] == ["-c", "2", "-W", "1", "-df", "-s"]
    assert big.detail == "0 of 2 answered, frag_needed mtu 1400 from 10.0.23.2"
    assert big.measured is not None and big.measured["errors"][0]["mtu"] == 1400
    web = probes["corp-to-srv-web"]
    assert web.ok and web.argv == ["netprobe", "tcp", "-W", "2", "10.0.40.10", "80"]


def test_describe_and_parse_cover_every_shape_netprobe_prints() -> None:
    assert parse_netprobe("ping: not json") is None
    assert parse_netprobe("[1, 2]") is None
    assert parse_netprobe('{"sent": 2}') == {"sent": 2}
    refused = {"target": "10.0.40.10", "port": 80, "open": False, "error": "refused"}
    assert describe(refused) == "port 80 not open: refused"
    opened = {"target": "10.0.40.10", "port": 80, "open": True, "connect_ms": 0.21}
    assert describe(opened) == "port 80 open, connected in 0.21 ms"
    looped = {
        "sent": 2,
        "received": 0,
        "errors": [{"from": "10.0.14.2", "kind": "ttl_exceeded", "count": 2}],
        "send_errors": [{"kind": "message_too_long", "count": 1}],
    }
    assert describe(looped) == (
        "0 of 2 answered, ttl_exceeded from 10.0.14.2, not sent: message_too_long"
    )


async def test_resolve_rules_say_what_the_host_was_told(tmp_path: Path) -> None:
    fake = make_fake(lookups={"h10": {**RESOLVED, "answers": ["10.0.40.11"]}, "inet": NXDOMAIN})
    report = await make_app(tmp_path, fake).intent_check(interval=0.01, converge_timeout=0.05)
    details = {r.rule_id: r.detail for r in report.rules if r.kind == "resolve"}
    assert details == {
        "corp-resolves-files": (
            "h10 resolves files.nettwin.test: 10.0.40.11 from 10.0.40.10, expected 10.0.40.10"
        ),
        "partner-resolves-files": (
            "inet resolves files.nettwin.test: NXDOMAIN from 10.0.40.10, expected 10.0.40.10"
        ),
    }
    # The lookup is one netprobe call per rule, run on the host the rule names.
    asked = [(n, a) for n, a in fake.calls if a[:2] == ("netprobe", "resolve")]
    argv = ("netprobe", "resolve", "-W", "2", "-n", "2", "files.nettwin.test")
    assert asked == [("h10", argv), ("inet", argv)]


async def test_lease_rules_say_what_the_host_was_given(tmp_path: Path) -> None:
    fake = make_fake(leases={"h10": {**CORP_LEASE, "router": "10.0.10.254"}, "h20": NO_OFFER})
    report = await make_app(tmp_path, fake).intent_check(interval=0.01, converge_timeout=0.05)
    details = {r.rule_id: r.detail for r in report.rules if r.kind == "lease"}
    assert details == {
        "corp-gets-lease": (
            "h10 asks for a lease on eth1: 10.0.10.100 in 10.0.10.0/24, router 10.0.10.254, "
            "nameservers 10.0.40.10, from 10.0.40.10 through relay 10.0.10.1, "
            "expected 10.0.10.0/24, router 10.0.10.1, nameservers 10.0.40.10"
        ),
        "guest-gets-lease": (
            "h20 asks for a lease on eth1: no server answered, "
            "expected 10.0.20.0/24, router 10.0.20.1, nameservers none"
        ),
    }
    # One exchange per rule, on the host and the interface the rule names.
    asked = [(n, a) for n, a in fake.calls if a[:2] == ("netprobe", "dhcp")]
    argv = ("netprobe", "dhcp", "-W", "2", "-n", "2", "eth1")
    assert asked == [("h10", argv), ("h20", argv)]


def test_describe_lease_covers_every_shape_netprobe_dhcp_prints() -> None:
    assert describe_lease(CORP_LEASE) == (
        "10.0.10.100 in 10.0.10.0/24, router 10.0.10.1, nameservers 10.0.40.10, "
        "from 10.0.40.10 through relay 10.0.10.1"
    )
    assert describe_lease(GUEST_LEASE) == (
        "10.0.20.100 in 10.0.20.0/24, router 10.0.20.1, nameservers none, "
        "from 10.0.40.10 through relay 10.0.20.1"
    )
    assert describe_lease(NO_OFFER) == "no server answered"
    unconfirmed = {**CORP_LEASE, "acked": False, "error": "no_ack"}
    assert describe_lease(unconfirmed) == "offered 10.0.10.100 by 10.0.40.10 and never confirmed"
    assert describe_lease({**unconfirmed, "error": "nak"}) == "offered 10.0.10.100 and then refused"
    assert describe_lease({**NO_OFFER, "error": "interface_down"}) == "interface_down"
    # A lease that came straight from a server on the same segment names no relay, and a
    # mask that is not a mask leaves no subnet to report.
    odd = {k: v for k, v in CORP_LEASE.items() if k not in ("relay", "subnet", "router")}
    assert describe_lease(odd) == (
        "10.0.10.100 in no subnet, router none, nameservers 10.0.40.10, from 10.0.40.10"
    )


def test_describe_lookup_covers_every_shape_netprobe_resolve_prints() -> None:
    assert describe_lookup(RESOLVED) == "10.0.40.10 from 10.0.40.10"
    assert describe_lookup(NXDOMAIN) == "NXDOMAIN from 10.0.40.10"
    assert describe_lookup(UNANSWERED) == "no answer from 10.0.40.53 (timeout)"
    assert describe_lookup({**RESOLVED, "answers": []}) == "no address from 10.0.40.10"
    second = {**RESOLVED, "failed": [{"server": "10.0.40.53", "error": "port_unreachable"}]}
    assert describe_lookup(second) == (
        "10.0.40.10 from 10.0.40.10; no answer from 10.0.40.53 (port_unreachable)"
    )
    none = {"name": "files.nettwin.test", "nameservers": [], "error": "no_nameservers"}
    assert describe_lookup(none) == "no nameserver configured"


async def test_a_probe_that_did_not_run_is_never_a_pass(tmp_path: Path) -> None:
    # Exit 0 with output that is not netprobe's JSON: the tool is missing or broken.
    fake = make_fake()
    fake.script_prefix("h10", ["netprobe", "icmp", "-c", "2"], "sh: netprobe: not found")
    app = make_app(tmp_path, fake)
    probes = {p.rule_id: p for p in await app.reachability()}
    assert not probes["corp-to-srv"].ok
    assert probes["corp-to-srv"].detail == "sh: netprobe: not found"
    assert probes["corp-to-srv"].measured is None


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
