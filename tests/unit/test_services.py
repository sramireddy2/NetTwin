"""Services, DNS records and resolvers: the ops, what a snapshot records, how it is restored."""

from __future__ import annotations

import json
from pathlib import Path

import pytest
from pydantic import ValidationError

from nettwin_core.allowlist import CommandNotAllowed, check
from nettwin_core.executor import FakeExecutor
from nettwin_core.models import NodeState, Snapshot
from nettwin_core.ops import (
    DhcpPool,
    DhcpRelay,
    DnsRecord,
    Service,
    SetMtu,
    SetResolver,
    Step,
    parse_ops,
    pool_words,
    render,
    resolv_conf,
    steps,
)
from nettwin_core.policy import Policy, load_policy
from nettwin_core.scenario import load_scenarios
from nettwin_core.settings import Settings
from nettwin_core.snapshot import (
    capture_node,
    nameservers,
    normalise_services,
    parse_nameservers,
    pool_overrides,
    record_overrides,
    relay_overrides,
    resolver_override,
    stopped_services,
)
from nettwin_core.topology import Node, load_topology, parse_topology
from twinlab.app import TwinLab
from twinlab.apply import apply_ops, check_node_supports, kernel_diff
from twinlab.snapshot import plan_resolver_restore, plan_restore, plan_service_restore

LAB = Path(__file__).resolve().parents[2] / "lab"

SRV = Node(name="srv", role="host", services=True)
H10 = Node(name="h10", role="host", resolver=["10.0.40.10"])
R3 = Node(name="r3", role="router")

#: `netsvc ctl status` with the DNS responder stopped and three names changed.
STATUS_CHANGED = {
    "services": {"dns": "stopped", "echo": "running", "http": "running"},
    "records": {
        "files.nettwin.test": ["10.0.40.10", "10.0.40.11"],
        "new.nettwin.test": ["10.0.40.12"],
    },
    "changed": {
        "stopped": ["dns"],
        "records": {
            "new.nettwin.test": ["10.0.40.12"],
            "files.nettwin.test": ["10.0.40.11", "10.0.40.10"],
            "srv.nettwin.test": [],
        },
    },
}
STATUS_AS_STARTED = {
    "services": {"dns": "running", "echo": "running", "http": "running"},
    "records": {"files.nettwin.test": ["10.0.40.10"], "srv.nettwin.test": ["10.0.40.10"]},
}


# --- ops ------------------------------------------------------------------------------------


def test_service_and_record_ops_render_as_control_commands() -> None:
    assert render(Service(name="dns", action="stop")) == [["netsvc", "ctl", "stop", "dns"]]
    assert render(Service(name="http", action="start")) == [["netsvc", "ctl", "start", "http"]]
    record = DnsRecord(name="Files.NetTwin.Test.", addresses=["10.0.40.11", "10.0.40.10"])
    assert record.name == "files.nettwin.test"
    assert render(record) == [
        ["netsvc", "ctl", "record", "set", "files.nettwin.test", "10.0.40.11", "10.0.40.10"]
    ]
    assert render(DnsRecord(name="files.nettwin.test", action="delete")) == [
        ["netsvc", "ctl", "record", "del", "files.nettwin.test"]
    ]


def test_set_resolver_writes_the_file_through_stdin_and_never_a_shell() -> None:
    op = SetResolver(nameservers=["10.0.40.53", "10.0.40.10"])
    assert steps(op) == [
        Step(["tee", "/etc/resolv.conf"], b"nameserver 10.0.40.53\nnameserver 10.0.40.10\n")
    ]
    assert render(op) == [["tee", "/etc/resolv.conf"]]
    # Every other op is argv only.
    assert steps(SetMtu(iface="eth1", mtu=1400)) == [
        Step(["ip", "link", "set", "dev", "eth1", "mtu", "1400"], None)
    ]


@pytest.mark.parametrize(
    "op",
    [
        {"kind": "service", "name": "ssh", "action": "stop"},
        {"kind": "service", "name": "dns", "action": "restart"},
        {"kind": "dns_record", "name": "files.nettwin.test"},
        {"kind": "dns_record", "name": "files.nettwin.test", "addresses": ["10.0.40.300"]},
        {"kind": "dns_record", "name": "files.nettwin.test", "addresses": ["2001:db8::1"]},
        {"kind": "dns_record", "name": "files.nettwin.test", "addresses": ["10.0.0.1", "10.0.0.1"]},
        {"kind": "dns_record", "name": "bad name.test", "addresses": ["10.0.0.1"]},
        {"kind": "dns_record", "name": "a..test", "addresses": ["10.0.0.1"]},
        {"kind": "dns_record", "name": "x; reboot", "addresses": ["10.0.0.1"]},
        {"kind": "dns_record", "name": "a.test", "action": "delete", "addresses": ["10.0.0.1"]},
        {
            "kind": "dns_record",
            "name": "a.test",
            "addresses": [f"10.0.0.{i}" for i in range(1, 10)],
        },
        {"kind": "set_resolver", "nameservers": []},
        {"kind": "set_resolver", "nameservers": ["10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"]},
        {"kind": "set_resolver", "nameservers": ["srv.nettwin.test"]},
        {"kind": "set_resolver", "nameservers": ["10.0.40.10\nnameserver 6.6.6.6"]},
    ],
)
def test_service_ops_reject_what_they_cannot_mean(op: dict) -> None:
    with pytest.raises(ValidationError):
        parse_ops([op])


def test_service_ops_parse_from_plain_dicts() -> None:
    ops = parse_ops(
        [
            {"kind": "service", "name": "dns", "action": "stop"},
            {"kind": "dns_record", "name": "files.nettwin.test", "addresses": ["10.0.40.11"]},
            {"kind": "set_resolver", "nameservers": ["10.0.40.10"]},
        ]
    )
    assert [type(op) for op in ops] == [Service, DnsRecord, SetResolver]


# --- topology labels ------------------------------------------------------------------------


def test_topology_labels_say_which_nodes_have_services_and_a_resolver() -> None:
    topo = load_topology(LAB / "topology.clab.yml")
    # The file server runs the services; the gateway runs the DHCP relay agent.
    assert {n for n, node in topo.nodes.items() if node.services} == {"srv", "r3"}
    assert {n: node.resolver for n, node in topo.nodes.items() if node.resolver} == {
        "h10": ["10.0.40.10"],
        "inet": ["10.0.40.10"],
    }
    # The agents read the same through the topology resource.
    by_name = {n["name"]: n for n in topo.to_resource()["nodes"]}
    assert by_name["h10"]["resolver"] == ["10.0.40.10"] and by_name["srv"]["services"] is True


def test_the_resolver_a_host_is_given_is_the_one_its_setup_script_writes() -> None:
    topo = load_topology(LAB / "topology.clab.yml")
    for name, node in topo.nodes.items():
        script = (LAB / "configs" / name / "setup.sh").read_text(encoding="utf-8")
        written = [ln for ln in script.splitlines() if "/etc/resolv.conf" in ln and ">" in ln]
        if not node.resolver:
            assert not written, f"{name} writes a resolver the topology does not declare"
            continue
        assert len(written) == 1, name
        text = written[0].split("'")[1].replace("\\n", "\n")
        assert text == resolv_conf(node.resolver), name


def test_resolver_labels_take_up_to_three_ipv4_addresses() -> None:
    def labels(value: object) -> list[str]:
        data = {"topology": {"nodes": {"h1": {"labels": {"resolver": value}}}}}
        return parse_topology(data).nodes["h1"].resolver

    assert labels("10.0.40.10, 10.0.40.11") == ["10.0.40.10", "10.0.40.11"]
    assert labels("") == []
    for bad in ("srv.nettwin.test", "10.0.40.10,", "1.1.1.1,2.2.2.2,3.3.3.3,4.4.4.4", "::1"):
        with pytest.raises(ValueError, match="resolver"):
            labels(bad)


# --- snapshot -------------------------------------------------------------------------------


def test_normalise_services_keeps_only_what_changed_in_a_stable_order() -> None:
    assert normalise_services(STATUS_AS_STARTED) is None
    assert normalise_services({}) is None
    assert normalise_services(STATUS_CHANGED) == {
        "stopped": ["dns"],
        "records": {
            "files.nettwin.test": ["10.0.40.10", "10.0.40.11"],
            "new.nettwin.test": ["10.0.40.12"],
            "srv.nettwin.test": [],
        },
    }
    assert list(normalise_services(STATUS_CHANGED)["records"]) == [
        "files.nettwin.test",
        "new.nettwin.test",
        "srv.nettwin.test",
    ]


def test_parse_nameservers_reads_resolv_conf_like_a_stub_resolver() -> None:
    conf = """# written by setup.sh
search nettwin.test
nameserver 10.0.40.10  # the file server
nameserver 2001:db8::53
nameserver not-an-address
options ndots:1
nameserver 10.0.40.11 ; old
nameserver 10.0.40.12
nameserver 10.0.40.13
"""
    assert parse_nameservers(conf) == ["10.0.40.10", "10.0.40.11", "10.0.40.12"]
    assert parse_nameservers("") == []


def test_a_resolver_is_recorded_only_when_it_is_not_the_one_the_host_is_meant_to_have() -> None:
    default = ["10.0.40.10"]
    assert resolver_override("nameserver 10.0.40.10\n", default) is None
    assert resolver_override("nameserver 10.0.40.53\n", default) == {"nameservers": ["10.0.40.53"]}
    # An empty file is a difference too, and one that still counts in the snapshot id.
    assert resolver_override("", default) == {"nameservers": []}
    extra = "nameserver 10.0.40.10\nnameserver 10.0.40.53\n"
    assert resolver_override(extra, default) == {"nameservers": ["10.0.40.10", "10.0.40.53"]}


def _host_fake(node: str) -> FakeExecutor:
    fake = FakeExecutor()
    for argv in (
        ["ip", "-j", "-4", "addr"],
        ["ip", "-j", "-d", "link"],
        ["ip", "-j", "-4", "route"],
    ):
        fake.script(node, argv, "[]")
    return fake


async def test_capture_reads_services_and_the_resolver_where_a_node_has_them() -> None:
    fake = _host_fake("srv").script("srv", ["netsvc", "ctl", "status"], json.dumps(STATUS_CHANGED))
    state = await capture_node(fake, SRV)
    assert stopped_services(state) == {"dns"}
    assert record_overrides(state)["srv.nettwin.test"] == []
    assert state.resolver is None
    assert ("srv", ("cat", "/etc/resolv.conf")) not in fake.calls

    fake = _host_fake("h10").script("h10", ["cat", "/etc/resolv.conf"], "nameserver 10.0.40.53\n")
    state = await capture_node(fake, H10)
    assert nameservers(state, H10.resolver) == ["10.0.40.53"]
    assert state.services is None
    assert ("h10", ("netsvc", "ctl", "status")) not in fake.calls

    fake = _host_fake("srv").script("srv", ["netsvc", "ctl", "status"], "not json")
    with pytest.raises(Exception, match="did not answer in JSON"):
        await capture_node(fake, SRV)


async def test_nodes_as_deployed_keep_the_snapshot_id_they_had() -> None:
    fake = _host_fake("srv").script(
        "srv", ["netsvc", "ctl", "status"], json.dumps(STATUS_AS_STARTED)
    )
    srv = await capture_node(fake, SRV)
    fake = _host_fake("h10").script("h10", ["cat", "/etc/resolv.conf"], "nameserver 10.0.40.10\n")
    h10 = await capture_node(fake, H10)
    assert srv.services is None and h10.resolver is None
    plain = {"srv": NodeState(addrs=[], links=[], routes=[]), "h10": NodeState(addrs=[], links=[])}
    golden = Snapshot.compute_id({"srv": srv, "h10": h10})
    assert golden == Snapshot.compute_id(plain)

    stopped = srv.model_copy(update={"services": {"stopped": ["dns"]}})
    moved = h10.model_copy(update={"resolver": {"nameservers": []}})
    assert Snapshot.compute_id({"srv": stopped, "h10": h10}) != golden
    assert Snapshot.compute_id({"srv": srv, "h10": moved}) != golden


# --- restore --------------------------------------------------------------------------------


def _argv(cmds: list) -> list[list[str]]:
    return [c.argv for c in cmds]


def test_restore_starts_stops_and_rewrites_records_until_the_node_matches() -> None:
    golden = NodeState()
    broken = NodeState(services=normalise_services(STATUS_CHANGED))
    assert _argv(plan_service_restore(broken, golden)) == [
        ["netsvc", "ctl", "start", "dns"],
        ["netsvc", "ctl", "record", "reset", "files.nettwin.test"],
        ["netsvc", "ctl", "record", "reset", "new.nettwin.test"],
        ["netsvc", "ctl", "record", "reset", "srv.nettwin.test"],
    ]
    assert _argv(plan_service_restore(golden, broken)) == [
        ["netsvc", "ctl", "stop", "dns"],
        ["netsvc", "ctl", "record", "set", "files.nettwin.test", "10.0.40.10", "10.0.40.11"],
        ["netsvc", "ctl", "record", "set", "new.nettwin.test", "10.0.40.12"],
        ["netsvc", "ctl", "record", "del", "srv.nettwin.test"],
    ]
    assert plan_service_restore(broken, broken) == []
    # Between two changed states only the difference is touched.
    other = NodeState(
        services={"stopped": ["dns", "http"], "records": {"new.nettwin.test": ["10.0.40.13"]}}
    )
    assert _argv(plan_service_restore(broken, other)) == [
        ["netsvc", "ctl", "stop", "http"],
        ["netsvc", "ctl", "record", "reset", "files.nettwin.test"],
        ["netsvc", "ctl", "record", "set", "new.nettwin.test", "10.0.40.13"],
        ["netsvc", "ctl", "record", "reset", "srv.nettwin.test"],
    ]


def test_restore_rewrites_resolv_conf_with_the_text_an_op_would_write() -> None:
    golden = NodeState()
    moved = NodeState(resolver={"nameservers": ["10.0.40.53"]})
    back = plan_resolver_restore(moved, golden, H10)
    assert [(c.argv, c.stdin) for c in back] == [
        (["tee", "/etc/resolv.conf"], b"nameserver 10.0.40.10\n")
    ]
    assert back[0].stdin == steps(SetResolver(nameservers=H10.resolver))[0].stdin
    forward = plan_resolver_restore(golden, moved, H10)
    assert forward[0].stdin == b"nameserver 10.0.40.53\n"
    assert plan_resolver_restore(golden, golden, H10) == []
    assert plan_resolver_restore(moved, moved, H10) == []


def test_restore_only_plans_service_and_resolver_steps_for_nodes_that_have_them() -> None:
    changed = NodeState(services={"stopped": ["dns"]}, resolver={"nameservers": ["10.0.40.53"]})
    assert plan_restore(changed, NodeState(), SRV).argv() == [["netsvc", "ctl", "start", "dns"]]
    assert plan_restore(changed, NodeState(), H10).argv() == [["tee", "/etc/resolv.conf"]]
    assert plan_restore(changed, NodeState(), R3).empty


# --- apply ----------------------------------------------------------------------------------


async def test_apply_sends_the_resolver_text_on_stdin() -> None:
    fake = FakeExecutor().on(lambda node, argv: "" if argv[0] in ("tee", "netsvc") else None)
    await apply_ops(
        fake, "h10", [SetResolver(nameservers=["10.0.40.53"]), Service(name="dns", action="stop")]
    )
    assert fake.calls == [
        ("h10", ("tee", "/etc/resolv.conf")),
        ("h10", ("netsvc", "ctl", "stop", "dns")),
    ]
    assert fake.stdin_log == [("h10", ("tee", "/etc/resolv.conf"), b"nameserver 10.0.40.53\n")]


def test_ops_are_refused_on_nodes_that_do_not_track_what_they_change() -> None:
    resolver = SetResolver(nameservers=["10.0.40.10"])
    stop = Service(name="dns", action="stop")
    record = DnsRecord(name="files.nettwin.test", addresses=["10.0.40.10"])
    check_node_supports(H10, [resolver])
    check_node_supports(SRV, [stop, record])
    check_node_supports(R3, [SetMtu(iface="eth1", mtu=1400)])
    for node, op in ((R3, resolver), (SRV, resolver), (H10, stop), (R3, record)):
        with pytest.raises(ValueError, match=node.name):
            check_node_supports(node, [op])


async def test_twinlab_refuses_such_an_op_before_it_touches_the_twin(tmp_path: Path) -> None:
    settings = Settings.from_env(
        {"NETTWIN_STATE_DIR": str(tmp_path), "NETTWIN_TOPOLOGY": str(LAB / "topology.clab.yml")}
    )
    fake = FakeExecutor()
    twin = TwinLab.from_settings(settings, executor=fake)
    with pytest.raises(ValueError, match="r3 has no resolver"):
        await twin.apply("r3", [SetResolver(nameservers=["10.0.40.10"])])
    with pytest.raises(ValueError, match="h10 runs no services"):
        await twin.apply("h10", [Service(name="dns", action="stop")])
    assert fake.calls == []


def test_change_diff_names_services_records_and_the_resolver() -> None:
    before = NodeState()
    after = NodeState(
        services={
            "stopped": ["dns"],
            "records": {"files.nettwin.test": ["10.0.40.11"], "srv.nettwin.test": []},
        },
        resolver={"nameservers": ["10.0.40.53"]},
    )
    assert kernel_diff(before, after) == [
        "service dns: running -> stopped",
        "dns files.nettwin.test: as started -> 10.0.40.11",
        "dns srv.nettwin.test: as started -> no record",
        "resolver: as deployed -> 10.0.40.53",
    ]
    assert kernel_diff(after, before) == [
        "service dns: stopped -> running",
        "dns files.nettwin.test: 10.0.40.11 -> as started",
        "dns srv.nettwin.test: no record -> as started",
        "resolver: 10.0.40.53 -> as deployed",
    ]
    assert kernel_diff(after, after) == []


# --- allowlist ------------------------------------------------------------------------------


@pytest.mark.parametrize(
    "cmd",
    [
        "netprobe resolve files.nettwin.test",
        "netprobe resolve -W 1 -n 3 files.nettwin.test",
        "cat /etc/resolv.conf",
        "netsvc ctl status",
        "ss -lntu",
        "ss -l -t -n",
        "ss -4lun",
    ],
)
def test_reads_for_services_are_allowed_unchanged(cmd: str) -> None:
    assert check(cmd).argv == cmd.split()


@pytest.mark.parametrize(
    "cmd",
    [
        "netprobe resolve",
        "netprobe resolve 10.0.40.10 files.nettwin.test",
        "netprobe resolve -f /etc/shadow files.nettwin.test",
        "netprobe resolve -n 9 files.nettwin.test",
        "netprobe resolve -p 5353 files.nettwin.test",
        "cat /etc/shadow",
        "cat /etc/resolv.conf /etc/shadow",
        "cat",
        "cat /etc/../etc/resolv.conf",
        "netsvc",
        "netsvc ctl",
        "netsvc ctl stop dns",
        "netsvc ctl reset",
        "netsvc ctl record set files.nettwin.test 10.0.40.11",
        "netsvc ctl -s /tmp/other.sock status",
        "netsvc -dns :5353",
        "ss",
        "ss -tn",
        "ss -K",
        "ss -lnt dst 10.0.40.10",
        "ss -lntp",
    ],
)
def test_writes_to_services_and_other_files_stay_refused(cmd: str) -> None:
    with pytest.raises(CommandNotAllowed):
        check(cmd)


# --- policy ---------------------------------------------------------------------------------


def _policy(rule: dict) -> Policy:
    targets = {"h10": {"node": "h10", "ip": "10.0.10.10"}}
    return Policy.model_validate({"targets": targets, "rules": [{"kind": "resolve", **rule}]})


def test_resolve_rule_normalises_the_name_and_sorts_what_it_expects() -> None:
    rule = _policy(
        {
            "id": "r",
            "src": "h10",
            "name": "Files.NetTwin.Test.",
            "expect": ["10.0.40.11", "10.0.40.10"],
        }
    ).rules[0]
    assert rule.name == "files.nettwin.test" and rule.expect == ["10.0.40.10", "10.0.40.11"]


@pytest.mark.parametrize(
    "rule",
    [
        {"id": "r", "src": "h99", "name": "files.nettwin.test", "expect": ["10.0.40.10"]},
        {"id": "r", "src": "h10", "name": "files nettwin", "expect": ["10.0.40.10"]},
        {"id": "r", "src": "h10", "name": "files.nettwin.test", "expect": []},
        {"id": "r", "src": "h10", "name": "files.nettwin.test", "expect": ["files"]},
        {"id": "r", "src": "h10", "name": "files.nettwin.test", "expect": ["2001:db8::1"]},
    ],
)
def test_resolve_rule_rejects_unknown_hosts_bad_names_and_bad_addresses(rule: dict) -> None:
    with pytest.raises(ValidationError):
        _policy(rule)


# --- DHCP: ops ------------------------------------------------------------------------------

CORP_POOL = {
    "kind": "dhcp_pool",
    "subnet": "10.0.10.0/24",
    "first": "10.0.10.100",
    "last": "10.0.10.199",
    "router": "10.0.10.1",
    "nameservers": ["10.0.40.10"],
}
#: What `netsvc ctl status` prints on the file server and on the gateway after a few changes.
DHCP_CHANGED = {
    "services": {"dhcp": "running", "dns": "running"},
    "records": {},
    "pools": {},
    "leases": [{"address": "10.0.10.100", "mac": "aa:c1:ab:59:28:18", "state": "bound"}],
    "changed": {
        "pools": {
            "10.0.20.0/24": None,
            "10.0.10.0/24": {
                "range": "10.0.10.100-10.0.10.199",
                "router": "10.0.10.254",
                "dns": ["10.0.40.10"],
                "lease_s": 3600,
            },
        }
    },
}
RELAY_CHANGED = {
    "services": {"relay": "running"},
    "records": {},
    "relays": {"eth3.20": "10.0.40.11"},
    "changed": {"relays": {"eth3.20": "10.0.40.11", "eth3.10": None}},
}


def test_dhcp_ops_render_as_control_commands() -> None:
    pool = parse_ops([CORP_POOL])[0]
    assert render(pool) == [
        [
            "netsvc",
            "ctl",
            "pool",
            "set",
            "10.0.10.0/24",
            "range=10.0.10.100-10.0.10.199",
            "router=10.0.10.1",
            "dns=10.0.40.10",
            "lease=3600",
        ]
    ]
    guest = DhcpPool(
        subnet="10.0.20.0/24", first="10.0.20.100", last="10.0.20.199", router="10.0.20.1"
    )
    assert render(guest)[0][5:] == [
        "range=10.0.20.100-10.0.20.199",
        "router=10.0.20.1",
        "lease=3600",
    ]
    two = DhcpPool.model_validate({**CORP_POOL, "nameservers": ["10.0.40.10", "10.0.40.11"]})
    assert "dns=10.0.40.10,10.0.40.11" in render(two)[0]
    assert render(DhcpPool(subnet="10.0.20.0/24", action="delete")) == [
        ["netsvc", "ctl", "pool", "del", "10.0.20.0/24"]
    ]
    assert render(DhcpRelay(iface="eth3.10", server="10.0.40.10")) == [
        ["netsvc", "ctl", "relay", "set", "eth3.10", "10.0.40.10"]
    ]
    assert render(DhcpRelay(iface="eth3.10", action="delete")) == [
        ["netsvc", "ctl", "relay", "del", "eth3.10"]
    ]
    assert render(Service(name="dhcp", action="stop")) == [["netsvc", "ctl", "stop", "dhcp"]]
    assert render(Service(name="relay", action="start")) == [["netsvc", "ctl", "start", "relay"]]
    # None of them needs standard input, and none is a shell.
    for op in (pool, guest, DhcpRelay(iface="eth3.10", server="10.0.40.10")):
        assert all(step.stdin is None and step.argv[0] == "netsvc" for step in steps(op))


def test_a_pool_may_name_a_router_outside_its_subnet() -> None:
    # A DHCP server hands out what it is told to, and a pool copied from another VLAN's
    # with the gateway left as it was is a mistake people make.
    op = DhcpPool.model_validate({**CORP_POOL, "router": "10.0.20.1"})
    assert op.router == "10.0.20.1"
    # A subnet written with a mask is the same subnet.
    masked = DhcpPool.model_validate({**CORP_POOL, "subnet": "10.0.10.0/255.255.255.0"})
    assert masked.subnet == "10.0.10.0/24"


@pytest.mark.parametrize(
    "op",
    [
        {**CORP_POOL, "subnet": "10.0.10.1/24"},
        {**CORP_POOL, "subnet": "corp"},
        {**CORP_POOL, "subnet": "10.0.10.0/31"},
        {**CORP_POOL, "subnet": "2001:db8::/64"},
        {**CORP_POOL, "first": "10.0.10.200"},
        {**CORP_POOL, "first": "10.0.10.0"},
        {**CORP_POOL, "last": "10.0.10.255"},
        {**CORP_POOL, "first": "10.0.11.100", "last": "10.0.11.199"},
        {**CORP_POOL, "subnet": "10.0.0.0/16", "first": "10.0.0.1", "last": "10.0.8.1"},
        {**CORP_POOL, "router": "0.0.0.0"},
        {**CORP_POOL, "router": "gateway"},
        {**CORP_POOL, "nameservers": ["10.0.40.10", "10.0.40.10"]},
        {**CORP_POOL, "nameservers": ["10.1.1.1", "10.1.1.2", "10.1.1.3", "10.1.1.4"]},
        {**CORP_POOL, "nameservers": ["255.255.255.255"]},
        {**CORP_POOL, "lease_s": 10},
        {**CORP_POOL, "lease_s": 30 * 24 * 3600},
        {"kind": "dhcp_pool", "subnet": "10.0.10.0/24"},
        {
            "kind": "dhcp_pool",
            "subnet": "10.0.10.0/24",
            "first": "10.0.10.100",
            "last": "10.0.10.199",
        },
        {**CORP_POOL, "action": "delete"},
        {"kind": "dhcp_relay", "iface": "eth3.10"},
        {"kind": "dhcp_relay", "iface": "eth3.10", "server": "srv"},
        {"kind": "dhcp_relay", "iface": "eth3.10", "server": "224.0.0.1"},
        {"kind": "dhcp_relay", "iface": "eth 3", "server": "10.0.40.10"},
        {"kind": "dhcp_relay", "iface": "eth3.10", "action": "delete", "server": "10.0.40.10"},
        {"kind": "service", "name": "relays", "action": "stop"},
    ],
)
def test_dhcp_ops_reject_what_they_cannot_mean(op: dict) -> None:
    with pytest.raises(ValidationError):
        parse_ops([op])


# --- DHCP: snapshot and restore -------------------------------------------------------------


def test_normalise_services_keeps_changed_pools_and_relays_and_drops_leases() -> None:
    assert normalise_services(DHCP_CHANGED) == {
        "pools": {
            "10.0.10.0/24": {
                "range": "10.0.10.100-10.0.10.199",
                "router": "10.0.10.254",
                "dns": ["10.0.40.10"],
                "lease_s": 3600,
            },
            "10.0.20.0/24": None,
        }
    }
    assert normalise_services(RELAY_CHANGED) == {
        "relays": {"eth3.10": None, "eth3.20": "10.0.40.11"}
    }
    # Leases are what clients did, not configuration: a server that only holds leases is
    # as it was started, and so keeps the snapshot id it always had.
    leased = {k: v for k, v in DHCP_CHANGED.items() if k != "changed"}
    assert normalise_services(leased) is None
    state = NodeState(services=normalise_services(DHCP_CHANGED))
    assert pool_overrides(state)["10.0.20.0/24"] is None
    assert relay_overrides(NodeState(services=normalise_services(RELAY_CHANGED))) == {
        "eth3.10": None,
        "eth3.20": "10.0.40.11",
    }
    assert pool_overrides(NodeState()) == {} and relay_overrides(NodeState()) == {}


def test_restore_puts_pools_back_set_deleted_or_as_started() -> None:
    golden = NodeState()
    broken = NodeState(services=normalise_services(DHCP_CHANGED))
    assert _argv(plan_service_restore(broken, golden)) == [
        ["netsvc", "ctl", "pool", "reset", "10.0.10.0/24"],
        ["netsvc", "ctl", "pool", "reset", "10.0.20.0/24"],
    ]
    wrong_gateway = [
        "range=10.0.10.100-10.0.10.199",
        "router=10.0.10.254",
        "dns=10.0.40.10",
        "lease=3600",
    ]
    assert _argv(plan_service_restore(golden, broken)) == [
        ["netsvc", "ctl", "pool", "set", "10.0.10.0/24", *wrong_gateway],
        ["netsvc", "ctl", "pool", "del", "10.0.20.0/24"],
    ]
    assert plan_service_restore(broken, broken) == []
    # A deleted pool and a pool that is as started are different things: going from one
    # to the other is a step, in both directions.
    deleted = NodeState(services={"pools": {"10.0.20.0/24": None}})
    assert _argv(plan_service_restore(deleted, golden)) == [
        ["netsvc", "ctl", "pool", "reset", "10.0.20.0/24"]
    ]
    assert _argv(plan_service_restore(golden, deleted)) == [
        ["netsvc", "ctl", "pool", "del", "10.0.20.0/24"]
    ]
    # The words a restore writes are the words the op writes.
    op = DhcpPool.model_validate({**CORP_POOL, "router": "10.0.10.254"})
    assert render(op)[0] == ["netsvc", "ctl", "pool", "set", "10.0.10.0/24", *wrong_gateway]


def test_restore_puts_relays_back_set_deleted_or_as_started() -> None:
    golden = NodeState()
    broken = NodeState(services=normalise_services(RELAY_CHANGED))
    assert _argv(plan_service_restore(broken, golden)) == [
        ["netsvc", "ctl", "relay", "reset", "eth3.10"],
        ["netsvc", "ctl", "relay", "reset", "eth3.20"],
    ]
    assert _argv(plan_service_restore(golden, broken)) == [
        ["netsvc", "ctl", "relay", "del", "eth3.10"],
        ["netsvc", "ctl", "relay", "set", "eth3.20", "10.0.40.11"],
    ]
    other = NodeState(services={"stopped": ["relay"], "relays": {"eth3.20": "10.0.40.11"}})
    assert _argv(plan_service_restore(broken, other)) == [
        ["netsvc", "ctl", "stop", "relay"],
        ["netsvc", "ctl", "relay", "reset", "eth3.10"],
    ]
    # A router that runs the relay agent gets these steps with its routing and kernel ones.
    gateway = Node(name="r3", role="router", services=True)
    wanted = _argv(plan_service_restore(broken, golden))
    assert plan_restore(broken, golden, gateway).argv() == wanted


def test_dhcp_ops_are_refused_on_nodes_that_run_no_services() -> None:
    pool = parse_ops([CORP_POOL])[0]
    relay = DhcpRelay(iface="eth3.10", server="10.0.40.10")
    check_node_supports(SRV, [pool])
    check_node_supports(Node(name="r3", role="router", services=True), [relay])
    for node, op in ((H10, pool), (H10, relay), (R3, relay)):
        with pytest.raises(ValueError, match=f"{node.name} runs no services"):
            check_node_supports(node, [op])


def test_change_diff_names_pools_and_relays() -> None:
    before = NodeState()
    after = NodeState(services=normalise_services(DHCP_CHANGED))
    assert kernel_diff(before, after) == [
        "dhcp pool 10.0.10.0/24: as started -> 10.0.10.100-10.0.10.199 router 10.0.10.254 "
        "dns 10.0.40.10 lease 3600s",
        "dhcp pool 10.0.20.0/24: as started -> no pool",
    ]
    assert kernel_diff(after, before) == [
        "dhcp pool 10.0.10.0/24: 10.0.10.100-10.0.10.199 router 10.0.10.254 dns 10.0.40.10 "
        "lease 3600s -> as started",
        "dhcp pool 10.0.20.0/24: no pool -> as started",
    ]
    relayed = NodeState(services=normalise_services(RELAY_CHANGED))
    assert kernel_diff(before, relayed) == [
        "dhcp relay eth3.10: as started -> not relayed",
        "dhcp relay eth3.20: as started -> to 10.0.40.11",
    ]
    assert kernel_diff(relayed, relayed) == []


# --- DHCP: the lab's own files agree with each other ---------------------------------------


def _flags(script: str, flag: str) -> list[str]:
    """The values of a repeated netsvc flag in a setup script, quotes removed."""
    words = (LAB / "configs" / script / "setup.sh").read_text(encoding="utf-8")
    out = []
    for line in words.splitlines():
        line = line.strip().removesuffix("\\").strip()
        while line.startswith(f"-{flag} "):
            rest = line[len(flag) + 2 :]
            if rest.startswith('"'):
                value, _, line = rest[1:].partition('"')
            else:
                value, _, line = rest.partition(" ")
            out.append(value)
            line = line.strip()
    return out


def test_the_fix_a_scenario_expects_writes_what_the_lab_starts_with() -> None:
    # A pool or relay that is set back to what the service was started with is no longer
    # reported as changed. A fix that wrote something slightly different would leave the
    # twin working and its snapshot different from golden for ever.
    started_pools = {}
    for flag in _flags("srv", "pool"):
        subnet, *words = flag.split()
        started_pools[subnet] = words + ["lease=3600"]
    started_relays = dict(flag.split("=") for flag in _flags("r3", "relay"))
    assert set(started_pools) == {"10.0.10.0/24", "10.0.20.0/24"}
    assert started_relays == {"eth3.10": "10.0.40.10", "eth3.20": "10.0.40.10"}

    fixes = 0
    for scenario in load_scenarios(LAB / "scenarios"):
        for ops in scenario.expected_fix.values():
            for op in ops:
                if isinstance(op, DhcpPool):
                    assert render(op)[0][5:] == started_pools[op.subnet], scenario.id
                    fixes += 1
                if isinstance(op, DhcpRelay):
                    assert op.server == started_relays[op.iface], scenario.id
                    fixes += 1
    assert fixes >= 5


def test_the_lease_rules_expect_what_the_pools_hand_out() -> None:
    policy = load_policy(LAB / "policy" / "intent.yaml")
    rules = {r.subnet: r for r in policy.rules if r.kind == "lease"}
    assert set(rules) == {"10.0.10.0/24", "10.0.20.0/24"}
    for flag in _flags("srv", "pool"):
        subnet, *words = flag.split()
        settings = dict(word.split("=") for word in words)
        assert settings["router"] == rules[subnet].router
        assert settings.get("dns", "").split(",") == (rules[subnet].nameservers or [""])
    assert pool_words("a-b", "r", [], 60) == ["range=a-b", "router=r", "lease=60"]


# --- DHCP: allowlist and policy ------------------------------------------------------------


@pytest.mark.parametrize(
    "cmd", ["netprobe dhcp eth1", "netprobe dhcp -W 1 -n 3 eth1", "netprobe dhcp eth3.10"]
)
def test_asking_for_a_lease_is_allowed(cmd: str) -> None:
    assert check(cmd).argv == cmd.split()


@pytest.mark.parametrize(
    "cmd",
    [
        "netprobe dhcp",
        "netprobe dhcp eth1 eth2",
        "netprobe dhcp -n 9 eth1",
        "netprobe dhcp -i eth1",
        "netprobe dhcp eth1;reboot",
        "netprobe dhcp an-interface-name-too-long",
        "netsvc ctl pool del 10.0.10.0/24",
        "netsvc ctl pool set 10.0.10.0/24 range=10.0.10.1-10.0.10.9 router=10.0.10.1",
        "netsvc ctl relay del eth3.10",
        "netsvc ctl stop relay",
        "netsvc -relay eth1=10.0.40.10",
        "udhcpc -i eth1",
    ],
)
def test_changing_dhcp_stays_refused(cmd: str) -> None:
    with pytest.raises(CommandNotAllowed):
        check(cmd)


def _lease_policy(rule: dict) -> Policy:
    targets = {"h10": {"node": "h10", "ip": "10.0.10.10"}}
    base = {"kind": "lease", "id": "x", "src": "h10", "iface": "eth1"}
    return Policy.model_validate({"targets": targets, "rules": [{**base, **rule}]})


def test_lease_rule_normalises_what_it_expects() -> None:
    rule = _lease_policy({"subnet": "10.0.10.0/24", "router": "10.0.10.1"}).rules[0]
    assert (rule.subnet, rule.router, rule.nameservers) == ("10.0.10.0/24", "10.0.10.1", None)
    ordered = {"nameservers": ["10.0.40.11", "10.0.40.10"]}
    listed = _lease_policy({"subnet": "10.0.10.0/24", "router": "10.0.10.1", **ordered}).rules[0]
    # The order is kept: a client asks its nameservers in the order it was given them.
    assert listed.nameservers == ["10.0.40.11", "10.0.40.10"]
    guest = {"subnet": "10.0.20.0/24", "router": "10.0.20.1", "nameservers": []}
    assert _lease_policy(guest).rules[0].nameservers == []


@pytest.mark.parametrize(
    "rule",
    [
        {"subnet": "10.0.10.1/24", "router": "10.0.10.1"},
        {"subnet": "corp", "router": "10.0.10.1"},
        {"subnet": "10.0.10.0/24", "router": "gateway"},
        {"subnet": "10.0.10.0/24", "router": "10.0.10.1", "nameservers": ["srv"]},
        {"subnet": "10.0.10.0/24", "router": "10.0.10.1", "iface": "eth 1"},
        {"subnet": "10.0.10.0/24", "router": "10.0.10.1", "src": "h99"},
        {"subnet": "10.0.10.0/24"},
    ],
)
def test_lease_rule_rejects_what_it_cannot_check(rule: dict) -> None:
    with pytest.raises(ValidationError):
        _lease_policy(rule)
