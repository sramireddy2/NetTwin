"""The kernel parameters the twin tracks.

Only these can be set through a typed op, and exactly these are captured in a snapshot, so
anything that can be changed can also be seen and rolled back. A snapshot stores a key only
when its value differs from the default below: a node that was never tuned records nothing.
"""

from __future__ import annotations

import re

#: key -> (default, lowest allowed, highest allowed)
GLOBAL_KEYS: dict[str, tuple[int, int, int]] = {
    "net.ipv4.ip_forward": (1, 0, 1),
    "net.ipv4.ip_default_ttl": (64, 1, 255),
    "net.ipv4.icmp_echo_ignore_all": (0, 0, 1),
}
#: per-interface leaf under net.ipv4.conf.<iface> -> (default, lowest, highest)
IFACE_LEAVES: dict[str, tuple[int, int, int]] = {
    "forwarding": (1, 0, 1),
}
#: `all` mirrors net.ipv4.ip_forward and `default` only seeds new interfaces; neither is state.
PSEUDO_IFACES = frozenset({"all", "default"})

CONF_PREFIX = "net.ipv4.conf."
_IFACE_RE = re.compile(r"^[A-Za-z0-9_:-]{1,15}(?:\.[0-9]{1,4})?$")
_LISTING_RE = re.compile(r"^\s*(\S+)\s*=\s*(\S+)\s*$")


def iface_key(iface: str, leaf: str) -> str:
    return f"{CONF_PREFIX}{iface}.{leaf}"


def split_iface_key(key: str) -> tuple[str, str] | None:
    """`net.ipv4.conf.eth3.10.forwarding` -> (`eth3.10`, `forwarding`); None for other keys."""
    if not key.startswith(CONF_PREFIX):
        return None
    iface, sep, leaf = key[len(CONF_PREFIX) :].rpartition(".")
    if not sep or not iface or not leaf:
        return None
    return iface, leaf


def spec(key: str) -> tuple[int, int, int] | None:
    """(default, lowest, highest) for a tracked key, None for anything else."""
    if key in GLOBAL_KEYS:
        return GLOBAL_KEYS[key]
    parts = split_iface_key(key)
    if parts is None:
        return None
    iface, leaf = parts
    if leaf not in IFACE_LEAVES or iface in PSEUDO_IFACES or not _IFACE_RE.fullmatch(iface):
        return None
    return IFACE_LEAVES[leaf]


def default(key: str) -> str:
    found = spec(key)
    if found is None:
        raise KeyError(key)
    return str(found[0])


def proc_path(key: str) -> str:
    """The slash form `sysctl` accepts for any key, including interfaces with a dot in the name.

    `sysctl net.ipv4.conf.eth3.10.forwarding` is read as eth3/10/forwarding and fails;
    `sysctl net/ipv4/conf/eth3.10/forwarding` names the VLAN sub-interface correctly.
    """
    parts = split_iface_key(key)
    if parts is None:
        return key.replace(".", "/")
    iface, leaf = parts
    return f"net/ipv4/conf/{iface}/{leaf}"


#: Most keys one `sysctl` read asks for. Four of the longest keys still fit the 200 characters
#: the read-only allowlist accepts for one command, and the allowlist enforces this bound too.
MAX_KEYS_PER_READ = 4


def capture_argvs(ifaces: list[str]) -> list[list[str]]:
    """The `sysctl` reads that cover every tracked key on a node with these interfaces.

    Listing the whole net.ipv4.conf tree would be one command, but it prints some thirty
    lines per interface and the output of a router would be cut off by the executor's cap.
    """
    keys = list(GLOBAL_KEYS)
    for iface in sorted(ifaces):
        if iface in PSEUDO_IFACES or not _IFACE_RE.fullmatch(iface):
            continue
        keys += [proc_path(iface_key(iface, leaf)) for leaf in IFACE_LEAVES]
    return [
        ["sysctl", *keys[i : i + MAX_KEYS_PER_READ]] for i in range(0, len(keys), MAX_KEYS_PER_READ)
    ]


def parse_overrides(listing: str) -> dict[str, str]:
    """Tracked keys whose value is not the default, from `sysctl` output (`key = value` lines).

    busybox and procps print a VLAN sub-interface as `eth3/10`; that is turned back into the
    interface's real name.
    """
    found: dict[str, str] = {}
    for line in listing.splitlines():
        match = _LISTING_RE.match(line)
        if not match:
            continue
        key, value = match.group(1), match.group(2)
        parts = split_iface_key(key)
        if parts is not None:
            key = iface_key(parts[0].replace("/", "."), parts[1])
        known = spec(key)
        if known is not None and value != str(known[0]):
            found[key] = value
    return dict(sorted(found.items()))
