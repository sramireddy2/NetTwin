from __future__ import annotations

from pathlib import Path

import pytest
from pydantic import ValidationError

from nettwin_core.policy import (
    NoSpofRule,
    Policy,
    ReachRule,
    RouteViaRule,
    load_policy,
    policy_sha256,
)


def test_load_policy_fixture(fixtures: Path) -> None:
    policy = load_policy(fixtures / "intent.yaml")
    assert set(policy.targets) == {"h1", "srv"}
    kinds = [r.kind for r in policy.rules]
    assert kinds == [
        "reach",
        "reach",
        "path_mtu",
        "ospf_full",
        "bgp_established",
        "no_route_leak",
        "no_spof",
    ]
    assert isinstance(policy.rule("core-spof"), NoSpofRule)
    assert isinstance(policy.rule("reach-h1-srv"), ReachRule)
    with pytest.raises(KeyError):
        policy.rule("nope")


def test_policy_rejects_unknown_target_and_duplicate_ids() -> None:
    targets = {"h1": {"node": "h1", "ip": "10.0.0.1"}}
    with pytest.raises(ValidationError):
        Policy(targets=targets, rules=[{"kind": "reach", "id": "a", "src": "h1", "dst": "srv"}])
    with pytest.raises(ValidationError):
        Policy(
            targets=targets,
            rules=[
                {"kind": "no_spof", "id": "a", "nodes": ["r1", "r2"]},
                {"kind": "no_spof", "id": "a", "nodes": ["r1", "r3"]},
            ],
        )
    with pytest.raises(ValidationError):
        Policy(
            targets=targets,
            rules=[{"kind": "reach", "id": "a", "src": "h1", "dst": "h1", "proto": "tcp"}],
        )


def test_route_via_rule_normalises_and_rejects_bad_addresses() -> None:
    rule = RouteViaRule(kind="route_via", id="p", node="r3", prefix="10.0.40.0/24", via="10.0.23.2")
    assert (rule.prefix, rule.via) == ("10.0.40.0/24", "10.0.23.2")
    with pytest.raises(ValidationError):
        RouteViaRule(kind="route_via", id="p", node="r3", prefix="10.0.40.1/24", via="10.0.23.2")
    with pytest.raises(ValidationError):
        RouteViaRule(kind="route_via", id="p", node="r3", prefix="10.0.40.0/24", via="eth2")


def test_loss_and_latency_rules_need_known_targets_and_sane_limits() -> None:
    targets = {"h1": {"node": "h1", "ip": "10.0.0.1"}, "srv": {"node": "srv", "ip": "10.0.0.2"}}
    policy = Policy(
        targets=targets,
        rules=[
            {"kind": "loss", "id": "l", "src": "h1", "dst": "srv"},
            {"kind": "latency", "id": "t", "src": "h1", "dst": "srv", "max_avg_ms": 20},
        ],
    )
    assert policy.rule("l").max_loss_pct == 0.5
    assert policy.rule("t").max_avg_ms == 20
    with pytest.raises(ValidationError):
        Policy(targets=targets, rules=[{"kind": "loss", "id": "l", "src": "h1", "dst": "nope"}])
    with pytest.raises(ValidationError):
        Policy(
            targets=targets,
            rules=[{"kind": "latency", "id": "t", "src": "h1", "dst": "srv", "max_avg_ms": 0}],
        )


def test_policy_sha256_is_stable(fixtures: Path) -> None:
    path = fixtures / "intent.yaml"
    assert policy_sha256(path) == policy_sha256(path)
    assert len(policy_sha256(path)) == 64
