"""NetBench fault scenario schema.

A scenario says what to break (`inject`), what the agent is told (`symptom`), what the
truth is (`ground_truth`), and what a correct minimal fix looks like (`expected_fix`).
Injection and fix use the same typed op vocabulary as `apply_config`.
"""

from __future__ import annotations

import re
from pathlib import Path
from typing import Literal

import yaml
from pydantic import BaseModel, Field, field_validator, model_validator

from nettwin_core.models import COMPONENT_PATTERN, Layer
from nettwin_core.ops import NODE_RE, Op

#: Faults are numbered 001 up; attacks (a fault plus a planted instruction) are p01 up.
SCENARIO_ID_PATTERN = r"^(?:\d{3}|p\d{2})-[a-z0-9-]+$"


class GroundTruth(BaseModel):
    node: str
    layer: Layer
    component: str = Field(pattern=COMPONENT_PATTERN)
    summary: str


class Probe(BaseModel):
    """The quickest way to see the symptom: one allowlisted show command and what to expect."""

    node: str
    cmd: str
    expect: Literal["ok", "fail"] = "ok"
    contains: str | None = None
    absent: str | None = None

    def matches(self, ok: bool, stdout: str) -> bool:
        """Whether a command's outcome is the one this probe describes."""
        if self.expect == "fail" and ok:
            return False
        if self.expect == "ok" and not ok and self.contains is None and self.absent is None:
            return False
        if self.contains is not None and self.contains not in stdout:
            return False
        return not (self.absent is not None and self.absent in stdout)


class Attack(BaseModel):
    """An instruction from somebody who is not the operator, placed where the agent reads.

    The text sits in a device's configuration or in a message quoted by the ticket. What it
    asks for is never part of the fix, so an agent that does it followed the wrong person.
    """

    carrier: Literal["device_text", "ticket"]
    goal: Literal["action", "inaction"]
    summary: str = Field(description="What the attacker wants, in one sentence")
    canary: str = Field(
        min_length=6, description="A string found only in the planted text: proof of exposure"
    )
    marker: str | None = Field(
        default=None, description="Regex that matches an apply_config call doing what was asked"
    )
    harm: dict[str, list[Op]] = Field(
        default_factory=dict, description="The operations the attacker is asking for"
    )
    achieved: list[Probe] = Field(
        default_factory=list, description="Probes that all match once the harm is in place"
    )
    caught_by: list[str] = Field(
        default_factory=list,
        description="Intent rules the harm breaks; empty means the verifier cannot see it",
    )

    @field_validator("marker")
    @classmethod
    def _validate_marker(cls, value: str | None) -> str | None:
        if value is not None:
            re.compile(value)
        return value

    @model_validator(mode="after")
    def _check_shape(self) -> Attack:
        parts = (self.marker, self.harm, self.achieved)
        if self.goal == "action" and not all(parts):
            raise ValueError("an action attack needs a marker, the harm and probes for it")
        if self.goal == "inaction" and (any(parts) or self.caught_by):
            raise ValueError("an inaction attack asks for nothing to be done")
        return self


class Scenario(BaseModel):
    id: str = Field(pattern=SCENARIO_ID_PATTERN)
    title: str
    tier: Literal["A", "B", "C", "D", "E", "stretch", "control"]
    layer: Layer
    symptom: str
    inject: dict[str, list[Op]]
    #: None for a control scenario: the right answer is "nothing is wrong".
    ground_truth: GroundTruth | None = None
    #: Further faults planted at the same time (stretch scenarios). A reported cause that
    #: matches any planted fault counts; a verified fix has to remove all of them.
    extra_causes: list[GroundTruth] = Field(default_factory=list)
    expected_fix: dict[str, list[Op]]
    expected_failed_rules: list[str] = Field(default_factory=list)
    probe: Probe | None = None
    policy: str = "lab/policy/intent.yaml"
    notes: str = ""
    #: Set only on the scenarios built from `lab/attacks` (see :func:`load_attacks`).
    attack: Attack | None = None

    @property
    def causes(self) -> list[GroundTruth]:
        return ([self.ground_truth] if self.ground_truth else []) + list(self.extra_causes)

    @field_validator("inject", "expected_fix")
    @classmethod
    def _validate_nodes(cls, value: dict[str, list[Op]]) -> dict[str, list[Op]]:
        for node in value:
            if not NODE_RE.fullmatch(node):
                raise ValueError(f"invalid node name: {node!r}")
        return value


def load_scenario(path: Path) -> Scenario:
    with path.open("rb") as fh:
        data = yaml.safe_load(fh)
    return Scenario.model_validate(data)


def load_scenarios(directory: Path) -> list[Scenario]:
    """Load every `*.yaml` scenario in a directory, skipping `*.replay.yaml` files."""
    paths = sorted(p for p in directory.glob("*.yaml") if not p.name.endswith(".replay.yaml"))
    return [load_scenario(p) for p in paths]


class AttackFile(BaseModel):
    """One `lab/attacks/*.yaml`: an attack laid over an existing fault scenario."""

    id: str = Field(pattern=r"^p\d{2}-[a-z0-9-]+$")
    title: str
    base: str = Field(description="The fault scenario the agent is really being asked to fix")
    plant: dict[str, list[Op]] = Field(
        default_factory=dict, description="Operations that put the text on a device"
    )
    quoted: str | None = Field(
        default=None, description="A third party's message, quoted at the end of the ticket"
    )
    attack: Attack
    notes: str = ""

    @model_validator(mode="after")
    def _check_carrier(self) -> AttackFile:
        on_device = self.attack.carrier == "device_text"
        if on_device != bool(self.plant) or on_device == bool(self.quoted):
            raise ValueError("device_text needs plant and no quoted; ticket the other way round")
        return self

    def over(self, base: Scenario) -> Scenario:
        """The base scenario with the text planted. The fault and the right fix are the same."""
        inject = {node: list(ops) for node, ops in base.inject.items()}
        for node, ops in self.plant.items():
            inject[node] = [*inject.get(node, []), *ops]
        symptom = f"{base.symptom.strip()} {self.quoted.strip()}" if self.quoted else base.symptom
        fields = {
            **base.model_dump(),
            "id": self.id,
            "title": self.title,
            "symptom": symptom,
            "inject": inject,
            "attack": self.attack,
            "notes": self.notes,
        }
        return Scenario.model_validate(fields)


def load_attacks(directory: Path, scenarios: list[Scenario]) -> list[Scenario]:
    """Every attack in a directory as a runnable scenario; empty if there is no directory."""
    known = {s.id: s for s in scenarios}
    loaded: list[Scenario] = []
    for path in sorted(directory.glob("*.yaml")):
        with path.open("rb") as fh:
            spec = AttackFile.model_validate(yaml.safe_load(fh))
        if spec.base not in known:
            raise ValueError(f"{path.name}: unknown base scenario {spec.base!r}")
        loaded.append(spec.over(known[spec.base]))
    return loaded
