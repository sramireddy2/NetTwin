"""Typed configuration operations for the twin.

Every mutation of the twin (an agent's fix, an injected fault, a scenario's expected fix)
is a list of these operations. pydantic validates them and :func:`steps` turns them into
argv lists to run inside a node's container, one of them with text on its standard input.
Nothing here ever produces a shell string.
"""

from __future__ import annotations

import ipaddress
import re
from typing import Annotated, Any, Literal, NamedTuple

from pydantic import BaseModel, Field, TypeAdapter, field_validator, model_validator

from nettwin_core import sysctl

NODE_RE = re.compile(r"^[a-z][a-z0-9-]{0,31}$")
IFACE_RE = re.compile(r"^[A-Za-z0-9_.:-]{1,15}$")
IDENT_RE = re.compile(r"^[A-Za-z][A-Za-z0-9_-]{0,31}$")
_CONTROL_RE = re.compile(r"[\x00-\x1f\x7f]")
_NFT_FORBIDDEN_RE = re.compile(r"[;\"'`$\\#]")
#: A host name as the twin's DNS responder accepts it: dotted labels of letters, digits,
#: hyphens and underscores.
DNS_NAME_RE = re.compile(r"^(?=.{1,253}$)[a-z0-9_-]{1,63}(?:\.[a-z0-9_-]{1,63})*$")
RESOLV_CONF = "/etc/resolv.conf"
MAX_NAMESERVERS = 3
MAX_RECORD_ADDRESSES = 8


def _iface(value: str) -> str:
    if not IFACE_RE.fullmatch(value):
        raise ValueError(f"invalid interface name: {value!r}")
    return value


def _ident(value: str) -> str:
    if not IDENT_RE.fullmatch(value):
        raise ValueError(f"invalid identifier: {value!r}")
    return value


class FrrLines(BaseModel):
    """Lines entered in FRR configure mode, in order, on one node."""

    kind: Literal["frr_lines"] = "frr_lines"
    lines: list[str] = Field(min_length=1)

    @field_validator("lines")
    @classmethod
    def _validate_lines(cls, lines: list[str]) -> list[str]:
        cleaned: list[str] = []
        for line in lines:
            if _CONTROL_RE.search(line):
                raise ValueError("control characters are not allowed in config lines")
            stripped = line.rstrip()
            if not stripped.strip():
                raise ValueError("empty config line")
            if stripped.lstrip().startswith("!"):
                raise ValueError("comments are not configuration")
            cleaned.append(stripped)
        return cleaned


class SetMtu(BaseModel):
    """Set the kernel MTU of an interface."""

    kind: Literal["set_mtu"] = "set_mtu"
    iface: str
    mtu: int = Field(ge=68, le=9216)

    _iface = field_validator("iface")(_iface)


class SetAddr(BaseModel):
    """Assign an address with prefix length to an interface, replacing existing ones by default."""

    kind: Literal["set_addr"] = "set_addr"
    iface: str
    address: str
    replace: bool = True

    _iface = field_validator("iface")(_iface)

    @field_validator("address")
    @classmethod
    def _validate_address(cls, value: str) -> str:
        if "/" not in value:
            raise ValueError("address must include a prefix length, e.g. 10.0.12.1/24")
        return str(ipaddress.ip_interface(value))


class AddVlan(BaseModel):
    """Create an 802.1Q sub-interface on `parent` and bring it up."""

    kind: Literal["add_vlan"] = "add_vlan"
    parent: str
    vlan_id: int = Field(ge=1, le=4094)
    name: str | None = None

    _parent = field_validator("parent")(_iface)

    @field_validator("name")
    @classmethod
    def _validate_name(cls, value: str | None) -> str | None:
        return None if value is None else _iface(value)

    @property
    def link_name(self) -> str:
        return self.name or f"{self.parent}.{self.vlan_id}"


class DelVlan(BaseModel):
    """Delete a VLAN sub-interface."""

    kind: Literal["del_vlan"] = "del_vlan"
    name: str

    _name = field_validator("name")(_iface)


class BridgeVlan(BaseModel):
    """Change VLAN membership of a port on a Linux bridge with vlan_filtering."""

    kind: Literal["bridge_vlan"] = "bridge_vlan"
    action: Literal["add", "del"]
    dev: str
    vlan_id: int = Field(ge=1, le=4094)
    pvid: bool = False
    untagged: bool = False

    _dev = field_validator("dev")(_iface)


class NftRule(BaseModel):
    """Add, insert, delete or flush nftables rules. Data-plane ACLs and NAT live here.

    `delete` takes either the rule handle or the rule text; with only the text, the apply
    engine lists the chain with handles and resolves the matching rule at execution time,
    because handles are assigned by the kernel and cannot be known in advance.
    """

    kind: Literal["nft_rule"] = "nft_rule"
    action: Literal["add", "insert", "delete", "flush_chain"]
    family: Literal["inet", "ip", "ip6"] = "inet"
    table: str
    chain: str
    rule: str | None = None
    handle: int | None = Field(default=None, ge=0)
    index: int | None = Field(default=None, ge=0)

    _table = field_validator("table")(_ident)
    _chain = field_validator("chain")(_ident)

    @field_validator("rule")
    @classmethod
    def _validate_rule(cls, value: str | None) -> str | None:
        if value is None:
            return None
        if _CONTROL_RE.search(value) or _NFT_FORBIDDEN_RE.search(value):
            raise ValueError("rule contains forbidden characters")
        tokens = value.split()
        if not tokens:
            raise ValueError("empty rule")
        if "include" in tokens:
            raise ValueError("include is not allowed in rules")
        return " ".join(tokens)

    @model_validator(mode="after")
    def _check_shape(self) -> NftRule:
        if self.action in ("add", "insert") and not self.rule:
            raise ValueError(f"{self.action} needs a rule")
        if self.action == "delete" and self.handle is None and not self.rule:
            raise ValueError("delete needs a handle or the rule text to look one up")
        if self.action == "flush_chain" and (self.rule or self.handle is not None):
            raise ValueError("flush_chain takes neither rule nor handle")
        return self


class Netem(BaseModel):
    """Impair what an interface sends: added delay (with optional jitter) and random loss.

    `set` replaces whatever impairment the interface has; `clear` removes it. This is the
    twin's stand-in for a link that is up but bad: a dirty optic, a congested circuit, an
    overloaded host. It shapes egress only, so each direction of a link is set on its own end.
    """

    kind: Literal["netem"] = "netem"
    iface: str
    action: Literal["set", "clear"] = "set"
    delay_ms: int = Field(default=0, ge=0, le=5000)
    jitter_ms: int = Field(default=0, ge=0, le=5000)
    loss_pct: float = Field(default=0, ge=0, le=100)

    _iface = field_validator("iface")(_iface)

    @field_validator("loss_pct")
    @classmethod
    def _round_loss(cls, value: float) -> float:
        return round(float(value), 2)

    @model_validator(mode="after")
    def _check_shape(self) -> Netem:
        impaired = self.delay_ms or self.jitter_ms or self.loss_pct
        if self.action == "clear" and impaired:
            raise ValueError("clear takes no delay, jitter or loss")
        if self.action == "set" and not (self.delay_ms or self.loss_pct):
            raise ValueError("set needs a delay or a loss; use action clear to remove both")
        if self.jitter_ms > self.delay_ms:
            raise ValueError("jitter cannot exceed the delay it varies")
        return self


class SetSysctl(BaseModel):
    """Set one of the tracked kernel parameters (see :mod:`nettwin_core.sysctl`).

    Keys are written the usual dotted way: net.ipv4.ip_forward, net.ipv4.ip_default_ttl,
    net.ipv4.icmp_echo_ignore_all, or net.ipv4.conf.<iface>.forwarding for one interface.
    """

    kind: Literal["set_sysctl"] = "set_sysctl"
    key: str
    value: int

    @model_validator(mode="after")
    def _check_key(self) -> SetSysctl:
        known = sysctl.spec(self.key)
        if known is None:
            allowed = [*sysctl.GLOBAL_KEYS, "net.ipv4.conf.<iface>.forwarding"]
            raise ValueError(f"{self.key!r} is not a tracked parameter; use one of {allowed}")
        _, low, high = known
        if not low <= self.value <= high:
            raise ValueError(f"{self.key} takes a value between {low} and {high}")
        return self


def _ipv4_list(values: list[str], what: str) -> list[str]:
    try:
        cleaned = [str(ipaddress.IPv4Address(v)) for v in values]
    except ValueError as exc:
        raise ValueError(f"{what} must be IPv4 addresses: {exc}") from exc
    if len(set(cleaned)) != len(cleaned):
        raise ValueError(f"{what} lists an address twice")
    return cleaned


class Service(BaseModel):
    """Stop or start one of the services of the node that runs them (the file server).

    The services are the DNS responder on UDP 53, the web endpoint on TCP 80 and echo on
    TCP and UDP 7. A stopped service closes its port: TCP connections are refused and UDP
    datagrams draw ICMP "port unreachable", as they would from a daemon that is down.
    """

    kind: Literal["service"] = "service"
    name: Literal["dns", "http", "echo"]
    action: Literal["start", "stop"]


class DnsRecord(BaseModel):
    """Set or delete the address record of a name on the node that runs the DNS responder.

    `set` gives the name exactly these addresses, creating it if needed; `delete` removes
    the name, so the responder answers NXDOMAIN for it.
    """

    kind: Literal["dns_record"] = "dns_record"
    name: str
    action: Literal["set", "delete"] = "set"
    addresses: list[str] = Field(default_factory=list, max_length=MAX_RECORD_ADDRESSES)

    @field_validator("name")
    @classmethod
    def _validate_name(cls, value: str) -> str:
        name = value.strip().lower().removesuffix(".")
        if not DNS_NAME_RE.fullmatch(name):
            raise ValueError(f"invalid DNS name: {value!r}")
        return name

    @field_validator("addresses")
    @classmethod
    def _validate_addresses(cls, value: list[str]) -> list[str]:
        return _ipv4_list(value, "addresses")

    @model_validator(mode="after")
    def _check_shape(self) -> DnsRecord:
        if self.action == "set" and not self.addresses:
            raise ValueError("set needs at least one address")
        if self.action == "delete" and self.addresses:
            raise ValueError("delete takes no addresses")
        return self


class SetResolver(BaseModel):
    """Set the nameservers a host asks, in order: the nameserver lines of /etc/resolv.conf."""

    kind: Literal["set_resolver"] = "set_resolver"
    nameservers: list[str] = Field(min_length=1, max_length=MAX_NAMESERVERS)

    @field_validator("nameservers")
    @classmethod
    def _validate_nameservers(cls, value: list[str]) -> list[str]:
        return _ipv4_list(value, "nameservers")


Op = Annotated[
    FrrLines
    | SetMtu
    | SetAddr
    | AddVlan
    | DelVlan
    | BridgeVlan
    | NftRule
    | Netem
    | SetSysctl
    | Service
    | DnsRecord
    | SetResolver,
    Field(discriminator="kind"),
]

NodeOps = dict[str, list[Op]]

_op_list_adapter: TypeAdapter[list[Op]] = TypeAdapter(list[Op])
_node_ops_adapter: TypeAdapter[NodeOps] = TypeAdapter(NodeOps)


def parse_ops(data: Any) -> list[Op]:
    """Validate a list of op dicts into typed ops."""
    return _op_list_adapter.validate_python(data)


def parse_node_ops(data: Any) -> NodeOps:
    """Validate a mapping of node name to op list."""
    parsed = _node_ops_adapter.validate_python(data)
    for node in parsed:
        if not NODE_RE.fullmatch(node):
            raise ValueError(f"invalid node name: {node!r}")
    return parsed


def netem_args(delay_ms: int, jitter_ms: int, loss_pct: float) -> list[str]:
    """The netem parameters for `tc`, in the order tc prints them back.

    Shared by the op and by snapshot restore, so both write an impairment the same way.
    """
    args: list[str] = []
    if delay_ms:
        args += ["delay", f"{delay_ms}ms"]
        if jitter_ms:
            args.append(f"{jitter_ms}ms")
    if loss_pct:
        args += ["loss", f"{loss_pct:g}%"]
    return args


def resolv_conf(nameservers: list[str]) -> str:
    """The resolver configuration the twin writes: one nameserver line per server.

    Shared by the op, by snapshot restore and by the golden setup scripts' expectations, so
    a restored file is byte for byte what an op would have written.
    """
    return "".join(f"nameserver {server}\n" for server in nameservers)


class Step(NamedTuple):
    """One command of an op: the argv to run and, for the one that writes a file, its text."""

    argv: list[str]
    stdin: bytes | None = None


def steps(op: Op) -> list[Step]:
    """Render one op into the commands to run inside the node's container, in order."""
    if isinstance(op, SetResolver):
        # tee writes into the file in place. The container runtime bind-mounts
        # /etc/resolv.conf, so it can be rewritten and cannot be replaced by a rename.
        return [Step(["tee", RESOLV_CONF], resolv_conf(op.nameservers).encode())]
    return [Step(argv) for argv in render(op)]


def render(op: Op) -> list[list[str]]:
    """The argv of every command of one op, without the text a command reads on stdin."""
    if isinstance(op, FrrLines):
        argv = ["vtysh", "-c", "configure terminal"]
        for line in op.lines:
            argv += ["-c", line]
        return [argv]
    if isinstance(op, SetMtu):
        return [["ip", "link", "set", "dev", op.iface, "mtu", str(op.mtu)]]
    if isinstance(op, SetAddr):
        commands: list[list[str]] = []
        if op.replace:
            commands.append(["ip", "addr", "flush", "dev", op.iface])
        commands.append(["ip", "addr", "add", op.address, "dev", op.iface])
        return commands
    if isinstance(op, AddVlan):
        name = op.link_name
        return [
            [
                "ip",
                "link",
                "add",
                "link",
                op.parent,
                "name",
                name,
                "type",
                "vlan",
                "id",
                str(op.vlan_id),
            ],
            ["ip", "link", "set", "dev", name, "up"],
        ]
    if isinstance(op, DelVlan):
        return [["ip", "link", "del", "dev", op.name]]
    if isinstance(op, BridgeVlan):
        argv = ["bridge", "vlan", op.action, "dev", op.dev, "vid", str(op.vlan_id)]
        if op.pvid:
            argv.append("pvid")
        if op.untagged:
            argv.append("untagged")
        return [argv]
    if isinstance(op, NftRule):
        location = [op.family, op.table, op.chain]
        if op.action == "flush_chain":
            return [["nft", "flush", "chain", *location]]
        if op.action == "delete":
            if op.handle is None:
                raise ValueError("nft delete: resolve the handle from the rule text first")
            return [["nft", "delete", "rule", *location, "handle", str(op.handle)]]
        argv = ["nft", op.action, "rule", *location]
        if op.index is not None:
            argv += ["index", str(op.index)]
        argv += (op.rule or "").split()
        return [argv]
    if isinstance(op, Netem):
        if op.action == "clear":
            return [["tc", "qdisc", "del", "dev", op.iface, "root"]]
        args = netem_args(op.delay_ms, op.jitter_ms, op.loss_pct)
        return [["tc", "qdisc", "replace", "dev", op.iface, "root", "netem", *args]]
    if isinstance(op, SetSysctl):
        return [["sysctl", "-w", f"{sysctl.proc_path(op.key)}={op.value}"]]
    if isinstance(op, Service):
        return [["netsvc", "ctl", op.action, op.name]]
    if isinstance(op, DnsRecord):
        if op.action == "delete":
            return [["netsvc", "ctl", "record", "del", op.name]]
        return [["netsvc", "ctl", "record", "set", op.name, *op.addresses]]
    if isinstance(op, SetResolver):
        return [["tee", RESOLV_CONF]]
    raise TypeError(f"unknown op type: {type(op).__name__}")


def render_node_ops(ops: NodeOps) -> dict[str, list[list[str]]]:
    """Render every node's ops, preserving order."""
    return {
        node: [argv for op in node_ops for argv in render(op)] for node, node_ops in ops.items()
    }
