"""Link impairments and kernel parameters: the ops, what a snapshot records, how it is restored."""

from __future__ import annotations

import hashlib
import json

import pytest
from pydantic import ValidationError

from nettwin_core import sysctl
from nettwin_core.allowlist import CommandNotAllowed, check
from nettwin_core.executor import FakeExecutor
from nettwin_core.models import NodeState, Snapshot
from nettwin_core.ops import Netem, SetSysctl, parse_ops, render
from nettwin_core.snapshot import capture_node, netems, normalise_qdiscs, sysctl_overrides
from nettwin_core.topology import Node
from twinlab.apply import kernel_diff
from twinlab.snapshot import plan_kernel_restore

#: `tc -j qdisc show` on a router with 150 ms +/- 10 ms and 2.5% loss on eth2.
TC_JSON = [
    {"kind": "noqueue", "handle": "0:", "dev": "lo", "root": True, "refcnt": 2, "options": {}},
    {"kind": "noqueue", "handle": "0:", "dev": "eth1", "root": True, "refcnt": 2, "options": {}},
    {
        "kind": "netem",
        "handle": "8001:",
        "dev": "eth2",
        "root": True,
        "refcnt": 9,
        "options": {
            "limit": 1000,
            "delay": {"delay": 0.15, "jitter": 0.01, "correlation": 0},
            "loss-random": {"loss": 0.025, "correlation": 0},
            "seed": 16345755802664094113,
            "ecn": False,
            "gap": 0,
        },
    },
]

#: busybox sysctl output on r3 with forwarding off on one VLAN sub-interface and a low TTL.
SYSCTL_LISTING = """\
net.ipv4.ip_forward = 1
net.ipv4.ip_default_ttl = 3
net.ipv4.icmp_echo_ignore_all = 0
net.ipv4.conf.eth1.forwarding = 1
net.ipv4.conf.eth3/10.forwarding = 0
net.ipv4.conf.all.forwarding = 0
net.ipv4.conf.lo.rp_filter = 2
"""


# --- ops ------------------------------------------------------------------------------------


def test_netem_renders_delay_jitter_and_loss() -> None:
    assert render(Netem(iface="eth2", delay_ms=150)) == [
        ["tc", "qdisc", "replace", "dev", "eth2", "root", "netem", "delay", "150ms"]
    ]
    assert render(Netem(iface="eth2", delay_ms=20, jitter_ms=5, loss_pct=2.5)) == [
        ["tc", "qdisc", "replace", "dev", "eth2", "root", "netem"]
        + ["delay", "20ms", "5ms", "loss", "2.5%"]
    ]
    assert render(Netem(iface="eth1", loss_pct=3)) == [
        ["tc", "qdisc", "replace", "dev", "eth1", "root", "netem", "loss", "3%"]
    ]
    assert render(Netem(iface="eth1", action="clear")) == [
        ["tc", "qdisc", "del", "dev", "eth1", "root"]
    ]


@pytest.mark.parametrize(
    "fields",
    [
        {"iface": "eth1"},
        {"iface": "eth1", "action": "clear", "delay_ms": 10},
        {"iface": "eth1", "jitter_ms": 5, "loss_pct": 1},
        {"iface": "eth1", "delay_ms": 10, "jitter_ms": 20},
        {"iface": "eth1", "loss_pct": 101},
        {"iface": "eth1", "delay_ms": 60000},
        {"iface": "eth1; reboot", "delay_ms": 10},
    ],
)
def test_netem_rejects_shapes_that_mean_nothing(fields: dict) -> None:
    with pytest.raises(ValidationError):
        Netem(**fields)


def test_set_sysctl_renders_a_path_that_survives_dotted_interface_names() -> None:
    assert render(SetSysctl(key="net.ipv4.ip_forward", value=0)) == [
        ["sysctl", "-w", "net/ipv4/ip_forward=0"]
    ]
    assert render(SetSysctl(key="net.ipv4.conf.eth3.10.forwarding", value=0)) == [
        ["sysctl", "-w", "net/ipv4/conf/eth3.10/forwarding=0"]
    ]


@pytest.mark.parametrize(
    ("key", "value"),
    [
        ("kernel.hostname", 1),
        ("net.ipv4.tcp_syncookies", 0),
        ("net.ipv4.ip_forward", 2),
        ("net.ipv4.ip_default_ttl", 0),
        ("net.ipv4.conf.all.forwarding", 0),
        ("net.ipv4.conf.default.forwarding", 0),
        ("net.ipv4.conf.eth1.rp_filter", 1),
        ("net.ipv4.conf.eth1/../../x.forwarding", 0),
    ],
)
def test_set_sysctl_only_takes_tracked_keys_in_range(key: str, value: int) -> None:
    with pytest.raises(ValidationError):
        SetSysctl(key=key, value=value)


def test_new_ops_parse_from_plain_dicts() -> None:
    ops = parse_ops(
        [
            {"kind": "netem", "iface": "eth1", "loss_pct": 3},
            {"kind": "set_sysctl", "key": "net.ipv4.icmp_echo_ignore_all", "value": 1},
        ]
    )
    assert isinstance(ops[0], Netem) and isinstance(ops[1], SetSysctl)


# --- what a snapshot records ----------------------------------------------------------------


def test_normalise_qdiscs_keeps_only_netem_in_plain_units() -> None:
    assert normalise_qdiscs(TC_JSON) == [
        {"dev": "eth2", "delay_ms": 150, "jitter_ms": 10, "loss_pct": 2.5}
    ]
    assert normalise_qdiscs(TC_JSON[:2]) is None


def test_parse_overrides_records_only_tracked_keys_off_their_default() -> None:
    assert sysctl.parse_overrides(SYSCTL_LISTING) == {
        "net.ipv4.conf.eth3.10.forwarding": "0",
        "net.ipv4.ip_default_ttl": "3",
    }
    assert sysctl.parse_overrides("") == {}


def test_capture_argvs_cover_every_interface_in_short_reads() -> None:
    argvs = sysctl.capture_argvs(["lo", "eth0", "eth1", "eth3", "eth3.10", "all", "default"])
    keys = [key for argv in argvs for key in argv[1:]]
    assert keys[:3] == list(sysctl.GLOBAL_KEYS)
    assert "net/ipv4/conf/eth3.10/forwarding" in keys
    assert not any("/all/" in key or "/default/" in key for key in keys)
    for argv in argvs:
        # Every read has to pass the verifier's read-only gate unchanged.
        assert check(" ".join(argv)).argv == argv


async def test_capture_node_reads_impairments_and_kernel_parameters() -> None:
    fake = FakeExecutor()
    fake.on(lambda node, argv: "[]" if argv[0] == "ip" else None)
    fake.script("h1", ["tc", "-j", "qdisc", "show"], json.dumps(TC_JSON))
    fake.on(lambda node, argv: SYSCTL_LISTING if argv[0] == "sysctl" else None)
    state = await capture_node(fake, Node(name="h1", role="host"))
    assert netems(state) == {"eth2": (150, 10, 2.5)}
    assert sysctl_overrides(state)["net.ipv4.ip_default_ttl"] == "3"


def test_an_untuned_node_keeps_the_id_it_had_before_these_fields_existed() -> None:
    # The id of a snapshot is a hash of every configured field. A node with no impairment
    # and default kernel parameters must hash as it did when NodeState had neither field.
    plain = NodeState(running_config="hostname r1")
    legacy = plain.model_dump(
        mode="json", exclude={"routes", "qdiscs", "sysctls", "services", "resolver"}
    )
    legacy_blob = json.dumps({"r1": legacy}, sort_keys=True, separators=(",", ":")).encode()
    assert Snapshot.compute_id({"r1": plain}) == hashlib.sha256(legacy_blob).hexdigest()
    impaired = plain.model_copy(update={"qdiscs": normalise_qdiscs(TC_JSON)})
    tuned = plain.model_copy(update={"sysctls": {"net.ipv4.ip_forward": "0"}})
    ids = {Snapshot.compute_id({"r1": s}) for s in (plain, impaired, tuned)}
    assert len(ids) == 3


# --- restore --------------------------------------------------------------------------------


def _argv(current: NodeState, target: NodeState) -> list[list[str]]:
    return [c.argv for c in plan_kernel_restore(current, target)]


def test_restore_clears_and_reapplies_impairments() -> None:
    clean = NodeState()
    slow = NodeState(qdiscs=[{"dev": "eth2", "delay_ms": 150, "jitter_ms": 0, "loss_pct": 0.0}])
    lossy = NodeState(qdiscs=[{"dev": "eth2", "delay_ms": 0, "jitter_ms": 0, "loss_pct": 3.0}])
    assert _argv(slow, clean) == [["tc", "qdisc", "del", "dev", "eth2", "root"]]
    assert _argv(clean, slow) == [
        ["tc", "qdisc", "replace", "dev", "eth2", "root", "netem", "delay", "150ms"]
    ]
    assert _argv(slow, lossy) == [
        ["tc", "qdisc", "replace", "dev", "eth2", "root", "netem", "loss", "3%"]
    ]
    assert _argv(slow, slow) == []


def test_restore_puts_kernel_parameters_back_to_default_or_to_the_target() -> None:
    clean = NodeState()
    deaf = NodeState(sysctls={"net.ipv4.icmp_echo_ignore_all": "1"})
    one_iface = NodeState(sysctls={"net.ipv4.conf.eth4.forwarding": "0"})
    assert _argv(deaf, clean) == [["sysctl", "-w", "net/ipv4/icmp_echo_ignore_all=0"]]
    assert _argv(clean, deaf) == [["sysctl", "-w", "net/ipv4/icmp_echo_ignore_all=1"]]
    assert _argv(one_iface, clean) == [["sysctl", "-w", "net/ipv4/conf/eth4/forwarding=1"]]


def test_restoring_ip_forward_accounts_for_what_it_does_to_every_interface() -> None:
    # Switching ip_forward off zeroes every interface's flag, and a snapshot taken then
    # records them all. Switching it back on sets them all to 1 again.
    off = NodeState(
        sysctls={
            "net.ipv4.ip_forward": "0",
            "net.ipv4.conf.eth1.forwarding": "0",
            "net.ipv4.conf.eth4.forwarding": "0",
        }
    )
    one_iface = NodeState(sysctls={"net.ipv4.conf.eth4.forwarding": "0"})
    assert _argv(off, NodeState()) == [["sysctl", "-w", "net/ipv4/ip_forward=1"]]
    # eth4 was 0 before and has to be 0 after, but the ip_forward write in between sets it
    # to 1, so it must be written again even though the two snapshots agree on it.
    assert _argv(off, one_iface) == [
        ["sysctl", "-w", "net/ipv4/ip_forward=1"],
        ["sysctl", "-w", "net/ipv4/conf/eth4/forwarding=0"],
    ]


def test_restore_skips_state_that_went_away_with_a_deleted_interface() -> None:
    vlan = {
        "ifname": "eth3.30",
        "mtu": 1500,
        "link": "eth3",
        "linkinfo": {"info_kind": "vlan", "info_data": {"id": 30}},
    }
    current = NodeState(
        links=[vlan],
        qdiscs=[{"dev": "eth3.30", "delay_ms": 50, "jitter_ms": 0, "loss_pct": 0.0}],
        sysctls={"net.ipv4.conf.eth3.30.forwarding": "0"},
    )
    argv = _argv(current, NodeState(links=[]))
    assert argv == [["ip", "link", "del", "dev", "eth3.30"]]


def test_change_diff_names_impairments_and_kernel_parameters() -> None:
    before = NodeState()
    after = NodeState(
        qdiscs=[{"dev": "eth2", "delay_ms": 150, "jitter_ms": 10, "loss_pct": 2.5}],
        sysctls={"net.ipv4.ip_forward": "0"},
    )
    assert kernel_diff(before, after) == [
        "eth2: netem none -> delay 150ms +/- 10ms loss 2.5%",
        "sysctl net.ipv4.ip_forward: 1 -> 0",
    ]
    assert kernel_diff(after, before) == [
        "eth2: netem delay 150ms +/- 10ms loss 2.5% -> none",
        "sysctl net.ipv4.ip_forward: 0 -> 1",
    ]


# --- reading them back through the allowlist ------------------------------------------------


@pytest.mark.parametrize(
    ("cmd", "argv"),
    [
        ("tc qdisc show", ["tc", "qdisc", "show"]),
        ("tc -s qdisc show dev eth2", ["tc", "-s", "qdisc", "show", "dev", "eth2"]),
        ("tc -j qdisc", ["tc", "-j", "qdisc"]),
        ("sysctl net.ipv4.conf.eth2.forwarding", ["sysctl", "net.ipv4.conf.eth2.forwarding"]),
        (
            "sysctl net.ipv4.conf.eth3.10.forwarding",
            ["sysctl", "net/ipv4/conf/eth3.10/forwarding"],
        ),
        (
            "sysctl -n net.ipv4.ip_forward net.ipv4.ip_default_ttl",
            ["sysctl", "-n", "net.ipv4.ip_forward", "net.ipv4.ip_default_ttl"],
        ),
        ("ping -c 10 10.0.0.1", ["ping", "-c", "10", "10.0.0.1"]),
        (
            "ping -c 50 -i 0.2 -q 10.0.23.2",
            ["ping", "-c", "50", "-i", "0.2", "-q", "10.0.23.2"],
        ),
        (
            "ping -c 400 -i 0.005 -W 1 -q 10.0.40.10",
            ["ping", "-c", "400", "-i", "0.005", "-W", "1", "-q", "10.0.40.10"],
        ),
    ],
)
def test_reads_for_degraded_links_are_allowed(cmd: str, argv: list[str]) -> None:
    assert check(cmd).argv == argv


@pytest.mark.parametrize(
    "cmd",
    [
        "tc qdisc add dev eth1 root netem delay 100ms",
        "tc qdisc del dev eth1 root",
        "tc qdisc replace dev eth1 root netem loss 3%",
        "tc filter show dev eth1",
        "tc qdisc show dev eth1 root extra",
        "sysctl net.ipv4.conf.eth1/../../../kernel/hostname",
        "sysctl net.ipv4..ip_forward",
        "sysctl net.ipv4.ip_forward=0",
        "sysctl a b c d e",
        "ping -c 11 10.0.0.1",
        "ping -c 400 -i 0.005 10.0.0.1",
        "ping -c 400 -i 0.2 -q 10.0.0.1",
        "ping -c 5 -i 0.001 -q 10.0.0.1",
        "ping -c 5 -i 2 10.0.0.1",
        "ping -c 5 -i 10.0.0.1",
    ],
)
def test_writes_and_floods_stay_refused(cmd: str) -> None:
    with pytest.raises(CommandNotAllowed):
        check(cmd)
