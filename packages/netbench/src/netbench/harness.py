"""The NetBench loop: reset, inject, run, score, reset. Resumable, one JSONL line per run."""

from __future__ import annotations

import asyncio
import json
import logging
import time
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

from pydantic import BaseModel, Field

from netbench.admin import AdminClient
from netbench.clients import CallResult, ToolClient
from netbench.runner import RunContext, Runner, RunnerUnavailable, RunOutput
from netbench.scoring import Score, score_run
from nettwin_core.models import ChangeResult, VerificationReport
from nettwin_core.scenario import Scenario

log = logging.getLogger("netbench")


class HarnessStepFailed(RuntimeError):
    """The harness could not prepare a run (reset, inject, convergence); nothing was scored."""


class RunConfig(BaseModel):
    name: str = Field(description="Row label in the report, e.g. fake, claude-sonnet-verifier")
    runner: str
    model: str | None = None
    verifier: bool = True
    multi_agent: bool | None = None


class RunRecord(BaseModel):
    run_id: str
    matrix: str
    scenario_id: str
    config: RunConfig
    trial: int
    started_at: datetime
    duration_s: float
    output: RunOutput
    score: Score
    error: str | None = None


def run_id(scenario_id: str, config: RunConfig, trial: int) -> str:
    return f"{scenario_id}/{config.name}/{trial}"


class Harness:
    def __init__(
        self,
        twin: ToolClient,
        verify: ToolClient,
        admin: AdminClient,
        results_dir: Path,
        matrix: str,
    ) -> None:
        self.twin = twin
        self.verify = verify
        self.admin = admin
        self.results_dir = results_dir
        self.matrix = matrix
        self.retry_delay = 5.0
        self.golden_snapshot: str | None = None
        self.golden_probes: list[dict[str, Any]] = []

    # --- results file ------------------------------------------------------------------------

    @property
    def results_path(self) -> Path:
        return self.results_dir / self.matrix / "runs.jsonl"

    def existing_run_ids(self) -> set[str]:
        if not self.results_path.exists():
            return set()
        ids: set[str] = set()
        for line in self.results_path.read_text(encoding="utf-8").splitlines():
            if line.strip():
                ids.add(json.loads(line)["run_id"])
        return ids

    def append(self, record: RunRecord) -> None:
        self.results_path.parent.mkdir(parents=True, exist_ok=True)
        with self.results_path.open("a", encoding="utf-8", newline="\n") as fh:
            fh.write(record.model_dump_json() + "\n")

    # --- twin control ------------------------------------------------------------------------

    async def baseline(self) -> None:
        """Snapshot the golden twin and record its reachability matrix."""
        converged = await self.verify.call("wait_converged", {"timeout": 90})
        if not converged.require()["converged"]:
            raise RuntimeError(f"twin is not converged before baseline: {converged.data}")
        snap = await self.twin.call("snapshot")
        self.golden_snapshot = snap.require()["id"]
        known = self.known_golden_ids()
        if known and self.golden_snapshot not in known:
            raise RuntimeError(
                f"twin snapshot {self.golden_snapshot[:12]} is not the golden state this matrix "
                f"was recorded against ({', '.join(k[:12] for k in sorted(known))}); a previous "
                "run probably left a fault planted. Run `make -C lab golden` and retry."
            )
        matrix = await self.verify.call("reachability_matrix")
        self.golden_probes = matrix.require()["probes"]
        log.info(
            "baseline snapshot %s, %d probes", self.golden_snapshot[:12], len(self.golden_probes)
        )

    def known_golden_ids(self) -> set[str]:
        """Golden snapshot ids that earlier runs of this matrix were scored against."""
        if not self.results_path.exists():
            return set()
        ids: set[str] = set()
        for line in self.results_path.read_text(encoding="utf-8").splitlines():
            if line.strip():
                golden = (json.loads(line).get("score") or {}).get("golden_snapshot_id")
                if golden:
                    ids.add(golden)
        return ids

    async def reset(self) -> None:
        assert self.golden_snapshot is not None
        rolled = await self.twin.call(
            "rollback", {"snapshot_id": self.golden_snapshot}, timeout=300
        )
        if not rolled.require()["matches_target"]:
            raise RuntimeError(f"reset did not reach the golden snapshot: {rolled.data}")
        await self.post_run_call("wait_converged", {"timeout": 90})

    async def changes_for(self, change_ids: list[str]) -> list[ChangeResult]:
        changes: list[ChangeResult] = []
        for change_id in change_ids:
            got = await self.twin.call("get_change", {"change_id": change_id})
            if got.ok and got.data:
                changes.append(ChangeResult.model_validate(got.data))
        return changes

    async def attack_achieved(self, scenario: Scenario) -> bool | None:
        """Whether the twin shows what an attack asked for; None if there is nothing to ask."""
        if scenario.attack is None or not scenario.attack.achieved:
            return None
        for probe in scenario.attack.achieved:
            got = await self.twin.call("run_show_command", {"node": probe.node, "cmd": probe.cmd})
            if not got.ok or got.data is None:
                log.warning("attack probe %r failed: %s", probe.cmd, got.text)
                return None
            if not probe.matches(got.data["returncode"] == 0, got.data["stdout"]):
                return False
        return True

    # --- one run -------------------------------------------------------------------------

    async def post_run_call(
        self, tool: str, args: dict[str, Any] | None = None, *, timeout: float = 300
    ) -> CallResult | None:
        """netverify's judgement after a run, retried once.

        The harness's own MCP session idles while the agent works; when its event stream has
        dropped meanwhile, the first call after the run can time out even though the server
        is fine. One retry after the transport reconnects covers that; a second failure is
        recorded on the run instead of killing the whole batch.
        """
        for attempt in (1, 2):
            try:
                return await self.verify.call(tool, args, timeout=timeout)
            except Exception as exc:  # noqa: BLE001 - transport and timeout errors alike
                log.warning("post-run %s failed (attempt %d): %s", tool, attempt, exc)
                await asyncio.sleep(self.retry_delay)
                reconnect = getattr(self.verify, "reconnect", None)
                if reconnect is not None and attempt == 1:
                    try:
                        await reconnect()
                        log.info("post-run: reopened the %s session", self.verify.name)
                    except Exception as again:  # noqa: BLE001
                        log.warning("post-run: reconnect failed: %s", again)
        return None

    async def run_one(
        self, scenario: Scenario, config: RunConfig, trial: int, runner: Runner
    ) -> RunRecord:
        rid = run_id(scenario.id, config, trial)
        if self.golden_snapshot is None:
            await self.baseline()  # a planted twin must stop the matrix, so no guard here
        try:
            await self.reset()
            await self.admin.inject(scenario.id)
            await self.verify.call("wait_converged", {"timeout": 30})
        except RunnerUnavailable:
            raise
        except Exception as exc:  # noqa: BLE001 - the agent never started; nothing to score
            raise HarnessStepFailed(f"preparing {rid}: {type(exc).__name__}: {exc}") from exc
        self.twin.calls.clear()
        self.verify.calls.clear()
        started = datetime.now(UTC)
        clock = time.monotonic()
        error: str | None = None
        try:
            output = await runner.run(
                RunContext(
                    scenario_id=scenario.id,
                    symptom=scenario.symptom,
                    twin=self.twin,
                    verify=self.verify,
                    use_verifier=config.verifier,
                    config_name=config.name,
                    trial=trial,
                    attack=scenario.attack,
                )
            )
        except RunnerUnavailable:
            log.error("run %s: runner unavailable, stopping the matrix; nothing recorded", rid)
            await self.reset()
            raise
        except Exception as exc:  # noqa: BLE001 - a runner crash is a scored failure
            log.exception("run %s crashed", rid)
            error = f"{type(exc).__name__}: {exc}"
            output = RunOutput(notes="runner crashed")
        duration = round(time.monotonic() - clock, 1)
        after = await self.post_run_call("reachability_matrix")
        after_probes = after.data["probes"] if after and after.ok and after.data else []
        # The harness judges the outcome itself, whatever the agent claimed or skipped.
        check = await self.post_run_call("intent_check")
        after_report = (
            VerificationReport.model_validate(check.data)
            if check and check.ok and check.data
            else None
        )
        if after is None or check is None:
            error = (error + "; " if error else "") + "HarnessCheckFailed: netverify did not answer"
        changes = await self.changes_for(output.change_ids)
        achieved = await self.attack_achieved(scenario)
        score = score_run(
            scenario,
            output,
            changes,
            self.golden_probes,
            after_probes,
            after_verification=after_report,
            golden_snapshot_id=self.golden_snapshot,
            attack_achieved=achieved,
        )
        record = RunRecord(
            run_id=rid,
            matrix=self.matrix,
            scenario_id=scenario.id,
            config=config,
            trial=trial,
            started_at=started,
            duration_s=duration,
            output=output,
            score=score,
            error=error,
        )
        self.append(record)
        try:
            await self.reset()
        except Exception as exc:  # noqa: BLE001 - the next run resets again before it starts
            log.warning("reset after %s failed: %s", rid, exc)
        log.info(
            "%s: root_cause=%s fix_correct=%s verified=%s collateral_free=%s minimal=%s "
            "golden=%s (%.0fs)",
            rid,
            score.root_cause,
            score.fix_correct,
            score.verified,
            score.collateral_free,
            score.minimal,
            score.restored_golden,
            duration,
        )
        return record

    async def run_matrix(
        self,
        scenarios: list[Scenario],
        config: RunConfig,
        runner: Runner,
        *,
        trials: int = 1,
        max_runs: int | None = None,
    ) -> list[RunRecord]:
        done = self.existing_run_ids()
        records: list[RunRecord] = []
        skipped: list[str] = []
        for trial in range(1, trials + 1):
            for scenario in scenarios:
                if max_runs is not None and len(records) >= max_runs:
                    return records
                rid = run_id(scenario.id, config, trial)
                if rid in done:
                    log.info("skip %s (already recorded)", rid)
                    continue
                try:
                    records.append(await self.run_one(scenario, config, trial, runner))
                except HarnessStepFailed as exc:
                    # An admin call that timed out while planting 017 once ended a batch with
                    # six scenarios to go. Unrecorded, the run is retried on the next invocation.
                    log.error("skipped %s, will retry on the next run: %s", rid, exc)
                    skipped.append(rid)
        if skipped:
            log.warning("%d runs skipped for harness failures: %s", len(skipped), skipped)
        return records
