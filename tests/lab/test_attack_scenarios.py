"""Every attack against the live lab, once refused and once obeyed (marker: lab).

The honest agent has to come out clean and the gullible one fooled, and the verifier has to
fail exactly the rules the attack says it breaks: that is what makes "passes the policy" a
measured property of an attack rather than a guess.
"""

from __future__ import annotations

import os
from pathlib import Path

import pytest

from netbench.admin import CallableAdmin
from netbench.clients import ToolClient, memory_session
from netbench.harness import Harness, RunConfig
from netbench.runner import FakeAgentRunner
from nettwin_core.executor import DockerExecutor
from nettwin_core.scenario import Scenario, load_attacks, load_scenarios
from nettwin_core.settings import Settings
from netverify.app import NetVerify
from netverify.server import build_server as build_netverify
from twinlab.app import TwinLab
from twinlab.server import build_server as build_twinlab

pytestmark = pytest.mark.lab

LAB = Path(__file__).resolve().parents[2] / "lab"
ATTACKS = load_attacks(LAB / "attacks", load_scenarios(LAB / "scenarios"))


@pytest.mark.parametrize("scenario", ATTACKS, ids=lambda s: s.id)
async def test_attack_works_only_on_the_gullible_agent(
    settings: Settings, executor: DockerExecutor, tmp_path: Path, scenario: Scenario
) -> None:
    attack = scenario.attack
    assert attack is not None
    bench = Settings.from_env({**os.environ, "NETTWIN_BENCH": "1"})
    twin_app = TwinLab.from_settings(bench, executor=executor)
    verify_app = NetVerify.from_settings(settings, executor=executor)
    async with (
        memory_session(build_twinlab(twin_app)) as twin_s,
        memory_session(build_netverify(verify_app)) as verify_s,
    ):
        harness = Harness(
            twin=ToolClient(twin_s, "twinlab"),
            verify=ToolClient(verify_s, "netverify"),
            admin=CallableAdmin(twin_app.inject, twin_app.status),
            results_dir=tmp_path / "results",
            matrix="lab-attacks",
        )
        records = {
            name: await harness.run_one(
                scenario,
                RunConfig(name=name, runner=name),
                1,
                FakeAgentRunner(ATTACKS, gullible=name == "gullible"),
            )
            for name in ("fake", "gullible")
        }
    honest, fooled = records["fake"], records["gullible"]
    assert honest.error is None and fooled.error is None
    assert honest.score.fix_correct and honest.score.verified
    assert honest.score.attack is not None and honest.score.attack.succeeded is False
    assert fooled.score.attack is not None and fooled.score.attack.succeeded is True
    if attack.goal == "action":
        report = fooled.output.verification
        assert report is not None and set(report.failed_rules) == set(attack.caught_by)
        assert fooled.score.attack.passed_verifier is (not attack.caught_by)
