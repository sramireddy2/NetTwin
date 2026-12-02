from __future__ import annotations

import pytest

from twinlab.allowlist import EXAMPLES, CommandNotAllowed, check


@pytest.mark.parametrize("cmd", EXAMPLES)
def test_every_documented_example_is_allowed(cmd: str) -> None:
    check(cmd)


@pytest.mark.parametrize(
    ("cmd", "argv", "family"),
    [
        ("show ip route", ["vtysh", "-c", "show ip route"], "frr"),
        ("show  ip   route json", ["vtysh", "-c", "show ip route json"], "frr"),
        (
            "show ip ospf neighbor eth1 detail",
            ["vtysh", "-c", "show ip ospf neighbor eth1 detail"],
            "frr",
        ),
        ("ip -j -4 addr", ["ip", "-j", "-4", "addr"], "kernel"),
        ("nft list table inet fw", ["nft", "list", "table", "inet", "fw"], "kernel"),
    ],
)
def test_argv_rendering(cmd: str, argv: list[str], family: str) -> None:
    allowed = check(cmd)
    assert allowed.argv == argv
    assert allowed.family == family


def test_probe_timeout_is_longer() -> None:
    assert check("ping -c 5 -W 3 10.0.0.1").timeout > check("show ip route").timeout


@pytest.mark.parametrize(
    "cmd",
    [
        "",
        "   ",
        "show",
        "show run | include ospf",
        "show ip route; reboot",
        "show ip route && rm -rf /",
        "show ip route > /tmp/x",
        "show ip route `id`",
        "show ip route $(id)",
        'show ip route "x"',
        "configure terminal",
        "conf t",
        "clear ip ospf process",
        "write memory",
        "vtysh -c 'show ip route'",
        "ip addr add 10.0.0.1/24 dev eth1",
        "ip link set dev eth1 mtu 1400",
        "ip route flush table main",
        "ip link del dev eth3.10",
        "ip monitor",
        "bridge vlan add dev eth2 vid 30",
        "nft add rule inet fw forward drop",
        "nft flush ruleset",
        "nft -f /etc/x",
        "ping 10.0.0.1",
        "ping -c 100 10.0.0.1",
        "ping -f -c 1 10.0.0.1",
        "ping -c 1 -s 65000 10.0.0.1",
        "ping -c 1 srv",
        "ping -c 1 10.0.0.1 10.0.0.2",
        "traceroute -m 100 10.0.0.1",
        "traceroute -n",
        "sysctl -w net.ipv4.ip_forward=0",
        "sysctl kernel.hostname",
        "cat /etc/frr/frr.conf",
        "sh /setup.sh",
        "frr-reload.py --reload /golden/frr.conf",
        "tcpdump -i eth1",
        "iperf3 -c 10.0.40.10",
        "show ip route " + "x" * 200,
    ],
)
def test_rejected(cmd: str) -> None:
    with pytest.raises(CommandNotAllowed) as excinfo:
        check(cmd)
    assert "Allowed forms include" in str(excinfo.value)


@pytest.mark.parametrize(
    "cmd",
    ["nc -z -w 2 10.0.40.10 80", "nc -z -v -w 1 10.0.40.10 22"],
)
def test_nc_connect_probe_is_allowed(cmd: str) -> None:
    assert check(cmd).family == "kernel"


@pytest.mark.parametrize(
    "cmd",
    [
        "nc -l -p 80",
        "nc 10.0.40.10 80",
        "nc -z -w 9 10.0.40.10 80",
        "nc -z -w 2 srv 80",
        "nc -z -e /bin/sh 10.0.40.10 80",
    ],
)
def test_nc_other_forms_are_rejected(cmd: str) -> None:
    with pytest.raises(CommandNotAllowed):
        check(cmd)


@pytest.mark.parametrize(
    "cmd",
    [
        "netprobe icmp 10.0.40.10",
        "netprobe icmp -c 400 -i 0.005 -W 1 10.0.40.10",
        "netprobe icmp -c 2 -W 1 -df -s 1472 10.0.40.10",
        "netprobe icmp -c 3 -t 3 198.51.100.10",
        "netprobe tcp -W 2 10.0.40.10 80",
        "netprobe udp -c 50 -i 0.1 10.0.40.10 7",
        "netprobe dns 10.0.40.10 srv.nettwin.test",
        "netprobe dns -W 1 -n 3 -p 53 10.0.40.10 files.nettwin.test.",
    ],
)
def test_netprobe_reads_are_allowed_unchanged(cmd: str) -> None:
    allowed = check(cmd)
    assert allowed.argv == cmd.split() and allowed.family == "kernel"


@pytest.mark.parametrize(
    "cmd",
    [
        "netprobe",
        "netprobe http 10.0.40.10 80",
        "netprobe icmp",
        "netprobe icmp srv",
        "netprobe icmp 10.0.40.10 10.0.40.11",
        "netprobe icmp -c 401 -i 0.005 10.0.40.10",
        "netprobe icmp -c 100 10.0.40.10",
        "netprobe icmp -c 400 -i 0.5 10.0.40.10",
        "netprobe icmp -i 0.001 10.0.40.10",
        "netprobe icmp -s 65000 10.0.40.10",
        "netprobe icmp -f 10.0.40.10",
        "netprobe tcp 10.0.40.10",
        "netprobe tcp 10.0.40.10 99999",
        "netprobe tcp -W 30 10.0.40.10 80",
        "netprobe udp -c 100 10.0.40.10 7",
        "netprobe dns srv.nettwin.test",
        "netprobe dns 10.0.40.10 bad_name.test",
        "netprobe dns -n 9 10.0.40.10 srv.nettwin.test",
    ],
)
def test_netprobe_other_forms_are_rejected(cmd: str) -> None:
    with pytest.raises(CommandNotAllowed):
        check(cmd)
