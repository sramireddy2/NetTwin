"""Read-only command allowlist shared by twinlab (run_show_command) and netverify (its executor).

A command string from an agent is split with shlex, checked for shell metacharacters,
and matched against a small set of read-only families. FRR commands must start with
`show` and are passed as a single `-c` argument to vtysh; everything else is run as argv.
No command ever reaches a shell.
"""

from __future__ import annotations

import ipaddress
import re
import shlex
from dataclasses import dataclass
from typing import Literal

from nettwin_core import sysctl

FRR_TIMEOUT = 10.0
KERNEL_TIMEOUT = 10.0
PROBE_TIMEOUT = 20.0

_TOKEN_RE = re.compile(r"^[A-Za-z0-9./:_,+-]+$")
_FORBIDDEN_RE = re.compile(r"[;|&<>`$'\"\\\r\n]")

FRR_FAMILIES: tuple[re.Pattern[str], ...] = tuple(
    re.compile(p)
    for p in (
        r"show version",
        r"show running-config(?: \S+)?",
        r"show interface(?: \S+){0,2}",
        r"show ip route(?: \S+){0,4}",
        r"show ip ospf(?: \S+){0,5}",
        r"show (?:ip )?bgp(?: \S+){0,7}",
        r"show ip prefix-list(?: \S+){0,3}",
        r"show route-map(?: \S+)?",
        r"show ip protocols?",
        r"show ip forwarding",
        r"show zebra(?: \S+){0,2}",
        r"show ip nht",
    )
)

_IP_FLAGS = {"-j", "-json", "-br", "-brief", "-d", "-details", "-4", "-s", "-stats", "-o"}
_IP_OBJECTS = {
    "addr",
    "address",
    "a",
    "link",
    "l",
    "route",
    "r",
    "neigh",
    "neighbour",
    "neighbor",
    "n",
}
_IP_VERBS_DENIED = {
    "add",
    "del",
    "delete",
    "set",
    "change",
    "replace",
    "flush",
    "append",
    "prepend",
    "up",
    "down",
    "monitor",
}
_BRIDGE_OBJECTS = {"vlan", "fdb", "link"}
_NFT_FLAGS = {"-a", "-s", "-j", "-n", "-nn"}
_TC_FLAGS = {"-s", "-j", "-d", "-p"}
_PING_INT_FLAGS = {"-c": (1, 400), "-W": (1, 3), "-w": (1, 10), "-s": (0, 9000), "-t": (1, 255)}
_PING_INTERVAL_RE = re.compile(r"^(?:1|0\.\d{1,3})$")
#: A loss measurement needs many packets sent quickly; these bounds keep one inside a probe
#: timeout and its output to a summary.
PING_MIN_INTERVAL = 0.005
PING_MAX_SECONDS = 10.0
PING_QUIET_ABOVE = 20
#: Every component between separators is non-empty, so a key can never climb out of net.ipv4.
_SYSCTL_RE = re.compile(r"^net[./]ipv4(?:[./][A-Za-z0-9_-]+)+$")
_DNS_NAME_RE = re.compile(r"^(?=.{1,253}$)[A-Za-z0-9-]{1,63}(?:\.[A-Za-z0-9-]{1,63})*\.?$")
#: netprobe flags per probe kind: an integer range, "interval" (seconds, as for ping -i) or
#: None for a switch that takes no value.
_NETPROBE_FLAGS: dict[str, dict[str, tuple[int, int] | str | None]] = {
    "icmp": {
        "-c": (1, 400),
        "-i": "interval",
        "-W": (1, 3),
        "-s": (8, 9000),
        "-t": (1, 255),
        "-df": None,
    },
    "tcp": {"-W": (1, 5)},
    "udp": {"-c": (1, 400), "-i": "interval", "-W": (1, 3), "-s": (12, 9000)},
    "dns": {"-W": (1, 5), "-p": (1, 65535), "-n": (1, 5)},
    "resolve": {"-W": (1, 5), "-n": (1, 5)},
    "dhcp": {"-W": (1, 5), "-n": (1, 5)},
}
_IFACE_RE = re.compile(r"^[A-Za-z0-9_.:-]{1,15}$")
#: Files that may be read whole. A host's resolver configuration is state the twin tracks.
_READABLE_FILES = frozenset({"/etc/resolv.conf"})
_SS_FLAGS_RE = re.compile(r"^-[ltun4]{1,5}$")
#: Default count and interval of each burst probe, for the ten-second bound.
_NETPROBE_BURST = {"icmp": (3, 1.0), "udp": (5, 0.2)}
_SYSCTL_PER_IFACE_RE = re.compile(r"^net\.ipv4\.(conf|neigh)\.(.+)\.([a-z0-9_]+)$")

EXAMPLES = (
    "show ip route",
    "show ip route 10.0.40.0/24",
    "show ip ospf neighbor",
    "show ip ospf interface eth1",
    "show bgp summary",
    "show bgp ipv4 unicast neighbors 203.0.113.2 advertised-routes",
    "show running-config",
    "ip -j -4 addr",
    "ip -j -d link show eth3.10",
    "ip route get 10.0.40.10",
    "bridge -j vlan show",
    "nft -a list ruleset",
    "ping -c 2 -W 1 -M do -s 1472 10.0.40.10",
    "traceroute -n -w 1 -m 8 10.0.40.10",
    "ping -c 50 -i 0.2 -q 10.0.23.2",
    "nc -z -w 2 10.0.40.10 80",
    "sysctl net.ipv4.ip_forward",
    "sysctl net.ipv4.conf.eth2.forwarding",
    "tc -s qdisc show dev eth2",
    "netprobe icmp -c 50 -i 0.2 10.0.23.2",
    "netprobe icmp -c 2 -df -s 1472 10.0.40.10",
    "netprobe tcp 10.0.40.10 80",
    "netprobe udp 10.0.40.10 7",
    "netprobe dns 10.0.40.10 srv.nettwin.test",
    "netprobe resolve files.nettwin.test",
    "netprobe dhcp eth1",
    "cat /etc/resolv.conf",
    "netsvc ctl status",
    "ss -lntu",
)


@dataclass(frozen=True)
class AllowedCommand:
    argv: list[str]
    family: Literal["frr", "kernel"]
    timeout: float


class CommandNotAllowed(ValueError):
    """Raised for anything outside the allowlist; the message explains what is allowed."""


def _deny(reason: str) -> CommandNotAllowed:
    return CommandNotAllowed(f"{reason}. Allowed forms include: " + "; ".join(EXAMPLES))


def _target(token: str) -> str:
    try:
        ipaddress.ip_address(token)
    except ValueError as exc:
        raise _deny(f"probe target must be an IP address, got {token!r}") from exc
    return token


def _check_ip(argv: list[str]) -> None:
    i = 1
    while i < len(argv) and argv[i] in _IP_FLAGS:
        i += 1
    if i >= len(argv) or argv[i] not in _IP_OBJECTS:
        raise _deny("ip: only addr, link, route and neigh objects may be read")
    rest = argv[i + 1 :]
    if rest and rest[0] in ("show", "list", "ls", "get"):
        rest = rest[1:]
    if len(rest) > 4 or any(t in _IP_VERBS_DENIED for t in rest):
        raise _deny("ip: only read forms are allowed")


def _check_bridge(argv: list[str]) -> None:
    i = 1
    while i < len(argv) and argv[i] in _IP_FLAGS:
        i += 1
    if i >= len(argv) or argv[i] not in _BRIDGE_OBJECTS:
        raise _deny("bridge: only vlan, fdb and link may be read")
    rest = argv[i + 1 :]
    if rest and rest[0] in ("show", "list"):
        rest = rest[1:]
    if len(rest) > 4 or any(t in _IP_VERBS_DENIED for t in rest):
        raise _deny("bridge: only read forms are allowed")


def _check_nft(argv: list[str]) -> None:
    i = 1
    while i < len(argv) and argv[i] in _NFT_FLAGS:
        i += 1
    rest = argv[i:]
    if not rest or rest[0] != "list":
        raise _deny("nft: only 'list' is allowed")
    if len(rest) < 2 or rest[1] not in ("ruleset", "tables", "table", "chain", "chains"):
        raise _deny(
            "nft: list ruleset | tables | table <family> <name> | chain <family> <table> <chain>"
        )
    if len(rest) > 5:
        raise _deny("nft: too many arguments")


def _check_tc(argv: list[str]) -> None:
    """tc [-s] [-j] qdisc show [dev IFACE]: read queueing disciplines, netem included."""
    i = 1
    while i < len(argv) and argv[i] in _TC_FLAGS:
        i += 1
    rest = argv[i:]
    if not rest or rest[0] != "qdisc":
        raise _deny("tc: only 'tc [-s] qdisc show [dev IFACE]' is allowed")
    rest = rest[1:]
    if rest and rest[0] in ("show", "list", "ls"):
        rest = rest[1:]
    if rest and not (len(rest) == 2 and rest[0] == "dev"):
        raise _deny("tc: only 'tc [-s] qdisc show [dev IFACE]' is allowed")


def _check_ping(argv: list[str]) -> None:
    i = 1
    target: str | None = None
    count, interval = 1, 1.0
    while i < len(argv):
        tok = argv[i]
        if tok in _PING_INT_FLAGS:
            lo, hi = _PING_INT_FLAGS[tok]
            if i + 1 >= len(argv) or not argv[i + 1].isdigit() or not lo <= int(argv[i + 1]) <= hi:
                raise _deny(f"ping: {tok} must be an integer between {lo} and {hi}")
            if tok == "-c":
                count = int(argv[i + 1])
            i += 2
        elif tok == "-i":
            value = argv[i + 1] if i + 1 < len(argv) else ""
            if not _PING_INTERVAL_RE.match(value) or float(value) < PING_MIN_INTERVAL:
                raise _deny(f"ping: -i takes seconds between {PING_MIN_INTERVAL} and 1")
            interval = float(value)
            i += 2
        elif tok == "-M":
            if i + 1 >= len(argv) or argv[i + 1] not in ("do", "dont", "want", "probe"):
                raise _deny("ping: -M takes do, dont, want or probe")
            i += 2
        elif tok == "-I":
            if i + 1 >= len(argv):
                raise _deny("ping: -I needs an interface")
            i += 2
        elif tok in ("-n", "-q", "-4"):
            i += 1
        elif tok.startswith("-"):
            raise _deny(f"ping: flag {tok} is not allowed")
        else:
            if target is not None:
                raise _deny("ping: exactly one target")
            target = _target(tok)
            i += 1
    if target is None:
        raise _deny("ping: missing target")
    if "-c" not in argv:
        raise _deny("ping: -c <count> is required")
    if count * interval > PING_MAX_SECONDS:
        raise _deny(
            f"ping: count times interval may not exceed {PING_MAX_SECONDS:.0f} seconds "
            "(for example -c 10, or -c 50 -i 0.2 -q)"
        )
    if count > PING_QUIET_ABOVE and "-q" not in argv:
        raise _deny(f"ping: more than {PING_QUIET_ABOVE} packets needs -q (summary only)")


def _check_traceroute(argv: list[str]) -> None:
    i = 1
    target: str | None = None
    limits = {"-w": (1, 5), "-m": (1, 20), "-q": (1, 3)}
    while i < len(argv):
        tok = argv[i]
        if tok in limits:
            lo, hi = limits[tok]
            if i + 1 >= len(argv) or not argv[i + 1].isdigit() or not lo <= int(argv[i + 1]) <= hi:
                raise _deny(f"traceroute: {tok} must be an integer between {lo} and {hi}")
            i += 2
        elif tok in ("-n", "-I", "-4"):
            i += 1
        elif tok.startswith("-"):
            raise _deny(f"traceroute: flag {tok} is not allowed")
        else:
            if target is not None:
                raise _deny("traceroute: exactly one target")
            target = _target(tok)
            i += 1
    if target is None:
        raise _deny("traceroute: missing target")


def _check_sysctl(argv: list[str]) -> None:
    rest = [t for t in argv[1:] if t != "-n"]
    if not 1 <= len(rest) <= sysctl.MAX_KEYS_PER_READ or not all(_SYSCTL_RE.match(k) for k in rest):
        raise _deny("sysctl: only reading net.ipv4.* keys is allowed")


def _sysctl_key(key: str) -> str:
    """Name a per-interface key so that sysctl finds an interface with a dot in its name.

    sysctl reads every dot as a separator, so net.ipv4.conf.eth3.10.forwarding has to be
    asked for as net/ipv4/conf/eth3.10/forwarding. Keys without such an interface, and keys
    already written with slashes, are passed through untouched.
    """
    match = _SYSCTL_PER_IFACE_RE.match(key)
    if "/" in key or match is None or "." not in match.group(2):
        return key
    return f"net/ipv4/{match.group(1)}/{match.group(2)}/{match.group(3)}"


def _check_nc(argv: list[str]) -> None:
    """nc -z -w N <ip> <port>: a TCP connect probe and nothing else."""
    i = 1
    positional: list[str] = []
    while i < len(argv):
        tok = argv[i]
        if tok == "-w":
            if i + 1 >= len(argv) or not argv[i + 1].isdigit() or not 1 <= int(argv[i + 1]) <= 5:
                raise _deny("nc: -w must be an integer between 1 and 5")
            i += 2
        elif tok in ("-z", "-v", "-4"):
            i += 1
        elif tok.startswith("-"):
            raise _deny(f"nc: flag {tok} is not allowed")
        else:
            positional.append(tok)
            i += 1
    if "-z" not in argv or len(positional) != 2:
        raise _deny("nc: only 'nc -z -w N <ip> <port>' is allowed")
    _target(positional[0])
    if not positional[1].isdigit() or not 1 <= int(positional[1]) <= 65535:
        raise _deny("nc: port must be between 1 and 65535")


def _port(token: str) -> None:
    if not token.isdigit() or not 1 <= int(token) <= 65535:
        raise _deny("netprobe: port must be between 1 and 65535")


def _check_netprobe(argv: list[str]) -> None:
    """netprobe icmp|tcp|udp|dns|resolve|dhcp: the twin's own probe, which answers in JSON.

    The bounds are the ones ping and nc have here: a burst lasts at most ten seconds and
    targets are addresses, never names (except the name a DNS probe asks about). `resolve`
    reads the host's own resolver configuration and no other file. `dhcp` asks for a lease
    on one interface and configures nothing; the lease it is given is the one that
    interface would hold anyway, so asking is as harmless as a ping.
    """
    kind = argv[1] if len(argv) > 1 else ""
    flags = _NETPROBE_FLAGS.get(kind)
    if flags is None:
        raise _deny("netprobe: the probe is one of icmp, tcp, udp, dns, resolve, dhcp")
    count, interval = _NETPROBE_BURST.get(kind, (1, 0.0))
    positional: list[str] = []
    i = 2
    while i < len(argv):
        tok = argv[i]
        if tok not in flags:
            if tok.startswith("-"):
                raise _deny(f"netprobe {kind}: flag {tok} is not allowed")
            positional.append(tok)
            i += 1
            continue
        spec = flags[tok]
        if spec is None:
            i += 1
            continue
        value = argv[i + 1] if i + 1 < len(argv) else ""
        if spec == "interval":
            if not _PING_INTERVAL_RE.match(value) or float(value) < PING_MIN_INTERVAL:
                raise _deny(f"netprobe {kind}: -i takes seconds between {PING_MIN_INTERVAL} and 1")
            interval = float(value)
        else:
            lo, hi = spec
            if not value.isdigit() or not lo <= int(value) <= hi:
                raise _deny(f"netprobe {kind}: {tok} must be an integer between {lo} and {hi}")
            if tok == "-c":
                count = int(value)
        i += 2
    if count * interval > PING_MAX_SECONDS:
        raise _deny(
            f"netprobe {kind}: count times interval may not exceed {PING_MAX_SECONDS:.0f} "
            "seconds (for example -c 50 -i 0.2)"
        )
    if kind == "icmp":
        if len(positional) != 1:
            raise _deny("netprobe icmp: exactly one target address")
        _target(positional[0])
    elif kind in ("tcp", "udp"):
        if len(positional) != 2:
            raise _deny(f"netprobe {kind}: a target address and a port")
        _target(positional[0])
        _port(positional[1])
    elif kind == "resolve":
        if len(positional) != 1 or not _DNS_NAME_RE.match(positional[0]):
            raise _deny("netprobe resolve: exactly one name to look up")
    elif kind == "dhcp":
        if len(positional) != 1 or not _IFACE_RE.match(positional[0]):
            raise _deny("netprobe dhcp: exactly one interface to ask on")
    else:
        if len(positional) != 2 or not _DNS_NAME_RE.match(positional[1]):
            raise _deny("netprobe dns: a server address and a name to look up")
        _target(positional[0])


def _check_cat(argv: list[str]) -> None:
    if len(argv) != 2 or argv[1] not in _READABLE_FILES:
        raise _deny("cat: only " + ", ".join(sorted(_READABLE_FILES)) + " may be read")


def _check_netsvc(argv: list[str]) -> None:
    """netsvc ctl status: the node's services, DNS records, DHCP pools, leases and relays."""
    if argv[1:] != ["ctl", "status"]:
        raise _deny("netsvc: only 'netsvc ctl status' is allowed")


def _check_ss(argv: list[str]) -> None:
    """ss -lntu: listening sockets, numeric. Nothing that filters, kills or follows."""
    flags = argv[1:]
    if not flags or not all(_SS_FLAGS_RE.match(f) for f in flags):
        raise _deny("ss: only the flags l, t, u, n and 4 are allowed, as in 'ss -lntu'")
    if "l" not in "".join(flags):
        raise _deny("ss: only listening sockets may be listed (-l)")


_KERNEL_CHECKS = {
    "ip": (_check_ip, KERNEL_TIMEOUT),
    "bridge": (_check_bridge, KERNEL_TIMEOUT),
    "nft": (_check_nft, KERNEL_TIMEOUT),
    "ping": (_check_ping, PROBE_TIMEOUT),
    "traceroute": (_check_traceroute, PROBE_TIMEOUT),
    "nc": (_check_nc, PROBE_TIMEOUT),
    "tc": (_check_tc, KERNEL_TIMEOUT),
    "netprobe": (_check_netprobe, PROBE_TIMEOUT),
    "cat": (_check_cat, KERNEL_TIMEOUT),
    "netsvc": (_check_netsvc, KERNEL_TIMEOUT),
    "ss": (_check_ss, KERNEL_TIMEOUT),
    "sysctl": (_check_sysctl, KERNEL_TIMEOUT),
}


def check(cmd: str) -> AllowedCommand:
    """Validate a command string and return the argv to execute inside the container."""
    if not cmd or not cmd.strip():
        raise _deny("empty command")
    if _FORBIDDEN_RE.search(cmd):
        raise _deny("shell metacharacters, quotes and pipes are not allowed")
    if len(cmd) > 200:
        raise _deny("command too long")
    try:
        argv = shlex.split(cmd)
    except ValueError as exc:
        raise _deny(f"could not parse command: {exc}") from exc
    if not argv:
        raise _deny("empty command")
    for tok in argv:
        if not _TOKEN_RE.match(tok):
            raise _deny(f"token {tok!r} contains characters that are not allowed")
    text = " ".join(argv)
    if argv[0] == "show":
        if not any(p.fullmatch(text) for p in FRR_FAMILIES):
            raise _deny(f"FRR command {text!r} is not in the allowlist")
        return AllowedCommand(argv=["vtysh", "-c", text], family="frr", timeout=FRR_TIMEOUT)
    checker = _KERNEL_CHECKS.get(argv[0])
    if checker is None:
        raise _deny(f"{argv[0]!r} is not an allowed program")
    fn, timeout = checker
    fn(argv)
    if argv[0] == "sysctl":
        argv = [argv[0], *(t if t == "-n" else _sysctl_key(t) for t in argv[1:])]
    return AllowedCommand(argv=argv, family="kernel", timeout=timeout)
