"""Snapshot, break the lab, roll back, and prove the state is byte-identical (marker: lab)."""

from __future__ import annotations

import asyncio
import json

import pytest

from nettwin_core.executor import DockerExecutor
from nettwin_core.ops import DnsRecord, Netem, Service, SetResolver, SetSysctl
from nettwin_core.settings import Settings
from twinlab.app import TwinLab

pytestmark = pytest.mark.lab

BREAK_R3 = [
    "vtysh",
    "-c",
    "conf t",
    "-c",
    "interface eth1",
    "-c",
    "no ip ospf area 0.0.0.1",
    "-c",
    "ip ospf area 0.0.0.0",
]


async def _wait_full(executor: DockerExecutor, node: str, count: int, timeout: float = 40) -> None:
    deadline = asyncio.get_running_loop().time() + timeout
    while True:
        res = await executor.exec(node, ["vtysh", "-c", "show ip ospf neighbor"])
        if res.stdout.count("Full") >= count:
            return
        if asyncio.get_running_loop().time() > deadline:
            raise AssertionError(f"{node} did not reach {count} Full neighbours:\n{res.stdout}")
        await asyncio.sleep(1)


async def test_snapshot_rollback_restores_frr_and_kernel_state(
    settings: Settings, executor: DockerExecutor
) -> None:
    app = TwinLab.from_settings(settings, executor=executor)
    await _wait_full(executor, "r1", 3)
    golden = await app.snapshot()

    # Break two things: an OSPF area on r3 and an MTU on r2.
    await executor.exec("r3", BREAK_R3)
    await executor.exec("r2", ["ip", "link", "set", "dev", "eth1", "mtu", "1400"])
    await asyncio.sleep(2)
    broken = await app.snapshot()
    assert broken.id != golden.id
    assert golden.diff(broken) == {"r2": ["links"], "r3": ["running_config"]}

    result = await app.rollback(golden.id)
    after = app.store.load(result["after"])
    assert result["matches_target"] is True, golden.diff(after)
    assert set(result["changed_nodes"]) == {"r2", "r3"}
    assert after.nodes["r3"].running_config == golden.nodes["r3"].running_config
    await _wait_full(executor, "r1", 3)


async def test_rollback_restores_impairments_and_kernel_parameters_in_both_directions(
    settings: Settings, executor: DockerExecutor
) -> None:
    app = TwinLab.from_settings(settings, executor=executor)
    golden = await app.snapshot()
    try:
        # A VLAN sub-interface has a dot in its name, which sysctl would read as a separator.
        await app.apply(
            "r3",
            [
                Netem(iface="eth2", delay_ms=40, jitter_ms=5, loss_pct=1.5),
                SetSysctl(key="net.ipv4.conf.eth3.20.forwarding", value=0),
            ],
        )
        await app.apply("h20", [SetSysctl(key="net.ipv4.ip_default_ttl", value=9)])
        tuned = await app.snapshot()
        assert golden.diff(tuned) == {"h20": ["sysctls"], "r3": ["qdiscs", "sysctls"]}
        assert tuned.nodes["r3"].qdiscs == [
            {"dev": "eth2", "delay_ms": 40, "jitter_ms": 5, "loss_pct": 1.5}
        ]
        assert tuned.nodes["r3"].sysctls == {"net.ipv4.conf.eth3.20.forwarding": "0"}

        # Back to golden: nothing impaired, every parameter at its default.
        cleared = await app.rollback(golden.id)
        assert cleared["matches_target"] is True
        qdiscs = await executor.exec("r3", ["tc", "qdisc", "show", "dev", "eth2"])
        assert "netem" not in qdiscs.stdout

        # And forward again: a snapshot that holds impairments can be restored too.
        restored = await app.rollback(tuned.id)
        assert restored["matches_target"] is True
        qdiscs = await executor.exec("r3", ["tc", "qdisc", "show", "dev", "eth2"])
        assert "delay 40ms" in qdiscs.stdout and "loss 1.5%" in qdiscs.stdout
        ttl = await executor.exec("h20", ["sysctl", "-n", "net.ipv4.ip_default_ttl"])
        assert ttl.stdout.strip() == "9"
    finally:
        final = await app.rollback(golden.id)
    assert final["matches_target"] is True


async def test_rollback_restores_services_records_and_resolvers_in_both_directions(
    settings: Settings, executor: DockerExecutor
) -> None:
    app = TwinLab.from_settings(settings, executor=executor)
    golden = await app.snapshot()

    async def status() -> dict:
        return json.loads((await executor.exec("srv", ["netsvc", "ctl", "status"])).stdout)

    try:
        await app.apply(
            "srv",
            [
                Service(name="dns", action="stop"),
                DnsRecord(name="files.nettwin.test", addresses=["10.0.40.11", "10.0.40.10"]),
                DnsRecord(name="srv.nettwin.test", action="delete"),
                DnsRecord(name="new.nettwin.test", addresses=["10.0.40.12"]),
            ],
        )
        change = await app.apply("h10", [SetResolver(nameservers=["10.0.40.53", "10.0.40.10"])])
        assert "resolver: as deployed -> 10.0.40.53, 10.0.40.10" in change.diff
        changed = await app.snapshot()
        assert golden.diff(changed) == {"h10": ["resolver"], "srv": ["services"]}
        wanted = {
            "stopped": ["dns"],
            "records": {
                "files.nettwin.test": ["10.0.40.10", "10.0.40.11"],
                "new.nettwin.test": ["10.0.40.12"],
                "srv.nettwin.test": [],
            },
        }
        assert changed.nodes["srv"].services == wanted
        assert changed.nodes["h10"].resolver == {"nameservers": ["10.0.40.53", "10.0.40.10"]}

        # Back to golden: every service up, every record and the resolver as deployed.
        cleared = await app.rollback(golden.id)
        assert cleared["matches_target"] is True
        now = await status()
        assert "changed" not in now and now["services"]["dns"] == "running"
        assert sorted(now["records"]) == ["files.nettwin.test", "srv.nettwin.test"]
        conf = await executor.exec("h10", ["cat", "/etc/resolv.conf"])
        assert conf.stdout == "nameserver 10.0.40.10\n"
        lookup = await executor.exec("h10", ["netprobe", "resolve", "files.nettwin.test"])
        assert lookup.ok and '"answers":["10.0.40.10"]' in lookup.stdout

        # And forward again: a snapshot that holds service changes can be restored too.
        restored = await app.rollback(changed.id)
        assert restored["matches_target"] is True
        assert (await status())["changed"] == wanted
        conf = await executor.exec("h10", ["cat", "/etc/resolv.conf"])
        assert conf.stdout == "nameserver 10.0.40.53\nnameserver 10.0.40.10\n"
    finally:
        final = await app.rollback(golden.id)
    assert final["matches_target"] is True
