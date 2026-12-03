"""Declarative intent policy.

`netverify.intent_check` evaluates these rules against the live twin. Rules reference
named targets (hosts) so scenarios and policies stay readable.
"""

from __future__ import annotations

import hashlib
import ipaddress
from pathlib import Path
from typing import Annotated, Literal

import yaml
from pydantic import BaseModel, Field, field_validator, model_validator

from nettwin_core.ops import DNS_NAME_RE, IFACE_RE


class Target(BaseModel):
    node: str
    ip: str

    @field_validator("ip")
    @classmethod
    def _validate_ip(cls, value: str) -> str:
        return str(ipaddress.ip_address(value))


class ReachRule(BaseModel):
    """`src` can (or must not) reach `dst` with the given protocol."""

    kind: Literal["reach"]
    id: str
    src: str
    dst: str
    proto: Literal["icmp", "tcp"] = "icmp"
    port: int | None = Field(default=None, ge=1, le=65535)
    expect: Literal["allow", "deny"] = "allow"

    @model_validator(mode="after")
    def _port_for_tcp(self) -> ReachRule:
        if self.proto == "tcp" and self.port is None:
            raise ValueError("tcp reach rules need a port")
        return self


class PathMtuRule(BaseModel):
    """Packets of `min_mtu` bytes with DF set must get through from `src` to `dst`."""

    kind: Literal["path_mtu"]
    id: str
    src: str
    dst: str
    min_mtu: int = Field(default=1500, ge=576, le=9216)


class LossRule(BaseModel):
    """A burst of pings from `src` to `dst` may lose at most `max_loss_pct` percent.

    A link can be up, routed and answering while it drops a few packets in every hundred.
    A two-ping reachability probe almost never notices; this rule sends enough to count.
    """

    kind: Literal["loss"]
    id: str
    src: str
    dst: str
    max_loss_pct: float = Field(default=0.5, ge=0, le=100)


class LatencyRule(BaseModel):
    """The average round trip from `src` to `dst` must stay within `max_avg_ms`."""

    kind: Literal["latency"]
    id: str
    src: str
    dst: str
    max_avg_ms: float = Field(default=50, gt=0)


class ResolveRule(BaseModel):
    """`src` must resolve `name` to exactly the addresses in `expect`.

    The host asks the nameservers in its own resolver configuration, as an application on
    it would. So the rule covers the three things a lookup needs: the host is pointed at
    the right server, the server can be reached on the DNS port, and it answers with the
    right addresses. An extra address is as wrong as a missing one: clients spread their
    connections over every address a name has.
    """

    kind: Literal["resolve"]
    id: str
    src: str
    name: str
    expect: list[str] = Field(min_length=1)

    @field_validator("name")
    @classmethod
    def _validate_name(cls, value: str) -> str:
        name = value.strip().lower().removesuffix(".")
        if not DNS_NAME_RE.fullmatch(name):
            raise ValueError(f"invalid DNS name: {value!r}")
        return name

    @field_validator("expect")
    @classmethod
    def _validate_expect(cls, value: list[str]) -> list[str]:
        return sorted(str(ipaddress.IPv4Address(v)) for v in value)


class LeaseRule(BaseModel):
    """A DHCP client on `iface` of `src` must be given a working configuration.

    The host asks the way a machine that has just been plugged in does, by broadcast, and
    goes through the whole exchange. The rule holds when a server confirms a lease whose
    address and mask make `subnet`, whose default router is `router` and, when the rule
    lists them, whose nameservers are exactly `nameservers` in that order. So it covers
    the relay agent on the gateway, the path to the server, the server itself and what its
    pool says. The host's own addressing is not touched: the probe configures nothing.
    """

    kind: Literal["lease"]
    id: str
    src: str
    iface: str
    subnet: str
    router: str
    nameservers: list[str] | None = None

    @field_validator("iface")
    @classmethod
    def _validate_iface(cls, value: str) -> str:
        if not IFACE_RE.fullmatch(value):
            raise ValueError(f"invalid interface name: {value!r}")
        return value

    @field_validator("subnet")
    @classmethod
    def _validate_subnet(cls, value: str) -> str:
        return str(ipaddress.IPv4Network(value, strict=True))

    @field_validator("router")
    @classmethod
    def _validate_router(cls, value: str) -> str:
        return str(ipaddress.IPv4Address(value))

    @field_validator("nameservers")
    @classmethod
    def _validate_nameservers(cls, value: list[str] | None) -> list[str] | None:
        return None if value is None else [str(ipaddress.IPv4Address(v)) for v in value]


class OspfFullRule(BaseModel):
    """`node` must have an OSPF neighbour in state Full on `iface`."""

    kind: Literal["ospf_full"]
    id: str
    node: str
    iface: str


class BgpEstablishedRule(BaseModel):
    """`node` must have an Established BGP session with `peer`."""

    kind: Literal["bgp_established"]
    id: str
    node: str
    peer: str

    @field_validator("peer")
    @classmethod
    def _validate_peer(cls, value: str) -> str:
        return str(ipaddress.ip_address(value))


class NoRouteLeakRule(BaseModel):
    """None of `prefixes` (or more specifics of them) may appear in `node`'s routing table."""

    kind: Literal["no_route_leak"]
    id: str
    node: str
    prefixes: list[str] = Field(min_length=1)

    @field_validator("prefixes")
    @classmethod
    def _validate_prefixes(cls, value: list[str]) -> list[str]:
        return [str(ipaddress.ip_network(p, strict=True)) for p in value]


class RouteViaRule(BaseModel):
    """`node`'s selected route to `prefix` must use `via` as one of its next hops.

    Reachability rules cannot see a path that works but is the wrong one: traffic pushed
    onto the long way round, or a link that is up and unused. This rule states the path.
    """

    kind: Literal["route_via"]
    id: str
    node: str
    prefix: str
    via: str

    @field_validator("prefix")
    @classmethod
    def _validate_prefix(cls, value: str) -> str:
        return str(ipaddress.ip_network(value, strict=True))

    @field_validator("via")
    @classmethod
    def _validate_via(cls, value: str) -> str:
        return str(ipaddress.ip_address(value))


class NoSpofRule(BaseModel):
    """No single link failure may partition the given set of nodes."""

    kind: Literal["no_spof"]
    id: str
    nodes: list[str] = Field(min_length=2)


Rule = Annotated[
    ReachRule
    | PathMtuRule
    | LossRule
    | LatencyRule
    | ResolveRule
    | LeaseRule
    | OspfFullRule
    | BgpEstablishedRule
    | NoRouteLeakRule
    | RouteViaRule
    | NoSpofRule,
    Field(discriminator="kind"),
]


class Policy(BaseModel):
    version: int = 1
    targets: dict[str, Target]
    rules: list[Rule]

    @model_validator(mode="after")
    def _check_references(self) -> Policy:
        seen: set[str] = set()
        for rule in self.rules:
            if rule.id in seen:
                raise ValueError(f"duplicate rule id: {rule.id}")
            seen.add(rule.id)
            if isinstance(rule, ReachRule | PathMtuRule | LossRule | LatencyRule):
                for name in (rule.src, rule.dst):
                    if name not in self.targets:
                        raise ValueError(f"rule {rule.id} references unknown target {name!r}")
            if isinstance(rule, ResolveRule | LeaseRule) and rule.src not in self.targets:
                raise ValueError(f"rule {rule.id} references unknown target {rule.src!r}")
        return self

    def rule(self, rule_id: str) -> Rule:
        for rule in self.rules:
            if rule.id == rule_id:
                return rule
        raise KeyError(rule_id)


def load_policy(path: Path) -> Policy:
    with path.open("rb") as fh:
        data = yaml.safe_load(fh)
    return Policy.model_validate(data)


def policy_sha256(path: Path) -> str:
    """Hash of the policy file bytes; bound into netverify attestations."""
    return hashlib.sha256(path.read_bytes()).hexdigest()
