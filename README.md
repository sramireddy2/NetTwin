<div align="center">

# NetTwin

**AI agents troubleshoot a network on a copy of it, and prove the fix before a person approves it.**

[![CI](https://github.com/sramireddy2/NetTwin/actions/workflows/ci.yml/badge.svg)](https://github.com/sramireddy2/NetTwin/actions/workflows/ci.yml)
![Python](https://img.shields.io/badge/Python-3.12%2B-3776AB?logo=python&logoColor=white)
![Go](https://img.shields.io/badge/Go-1.24-00ADD8?logo=go&logoColor=white)
![FRRouting](https://img.shields.io/badge/FRRouting-10.2-E4572E)
![containerlab](https://img.shields.io/badge/containerlab-0.79-0A7BBB)
![Docker](https://img.shields.io/badge/Docker-WSL2-2496ED?logo=docker&logoColor=white)
![nftables](https://img.shields.io/badge/nftables-NAT%20%26%20filters-FCC624?logo=linux&logoColor=black)
<br>
![MCP](https://img.shields.io/badge/MCP-2%20servers-6E56CF)
![Claude Code](https://img.shields.io/badge/Claude%20Code-agent%20team-D97757?logo=claude&logoColor=white)
![Ollama](https://img.shields.io/badge/Ollama-local%20models-111111?logo=ollama&logoColor=white)
![uv](https://img.shields.io/badge/uv-workspace-DE5FE9?logo=uv&logoColor=white)
![pytest](https://img.shields.io/badge/pytest-tested-0A9EDC?logo=pytest&logoColor=white)
![License: MIT](https://img.shields.io/badge/License-MIT-3DA639)

</div>

Many network outages start with a change: an OSPF area typed wrong, a firewall rule in the wrong place, an MTU that doesn't match the other end of the link. Finding and fixing that is careful work, and nobody wants an AI experimenting on production routers to speed it up.

So NetTwin gives the AI a copy to work on. The copy, the "digital twin", is a small company network that runs in containers on one laptop: five routers running real routing software, a VLAN switch and four hosts. A fault gets planted, a team of Claude agents gets the trouble ticket, and they investigate and repair it the way a network engineer would. A separate verifier then checks the result against the network's rules, and only a verified change is offered to a person for approval. Nothing here ever touches a real device.

## See it work

![A real NetTwin run: the agent team's first fix leaks a route, the verifier rejects it, the team rolls back and restores the missing NAT rule, and the harness scores the run](docs/media/demo-019.svg)

This is a real run, recorded from the terminal; only the long pauses, where the model is thinking, are shortened. The guest VLAN has lost internet access because the NAT rule on the edge router is gone. Three investigators read the network in parallel, and the team's first fix is wrong: it advertises the guest subnet to the ISP, which is a route leak. The verifier catches it, the commander rolls the change back, and the second attempt restores the NAT rule (after twinlab refuses one malformed rule). Only then does the verifier pass and the change get exported. The last block is the harness scoring the run from the twin itself.

## How it works

1. **A copy of the network.** [containerlab](https://containerlab.dev) starts ten containers inside WSL2: four routers and an ISP router running [FRRouting](https://frrouting.org) for OSPF and BGP, with nftables for NAT and filtering, a Linux-bridge switch carrying the corporate and guest VLANs, and Alpine hosts for users, a server and "the internet".
2. **A planted fault.** The benchmark breaks the network on purpose, one of 53 scenarios, through an admin route the agents can't see or call.
3. **An agent team.** [Claude Code](https://github.com/anthropics/claude-code) subagents take the ticket: an incident commander, three investigators (layer 2, layer 3 and policy) working in parallel, and a change agent. They can only act through two [MCP](https://modelcontextprotocol.io) servers, and every change is a typed, validated operation with a snapshot before and after. There is no shell.
4. **A verifier, then a person.** The verifier starts with a fresh context and sees only the before and after snapshots, the intent policy and the ticket. If every rule passes, the result is signed, and exporting the change still needs an operator's approval.

```mermaid
flowchart TB
  SYM([Trouble ticket]) --> IC
  subgraph HOST["Agent runtime (Claude Code subagents)"]
    IC[Incident commander]
    L2[L2 investigator]
    L3[L3 investigator]
    POL[Policy investigator]
    CA[Change agent]
    VER[Verifier<br/>fresh context, state only]
    IC --> L2 & L3 & POL
    L2 & L3 & POL --> CA
  end
  subgraph MCP["MCP boundary (typed tools, no shell)"]
    NL[twinlab<br/>run_show_command, apply_config,<br/>snapshot, rollback,<br/>lab://topology, export_change]
    NV[netverify<br/>reachability_matrix, route_diff,<br/>intent_check, signed attestation]
    SS[(snapshot store<br/>content-addressed)]
  end
  subgraph TWIN["Digital twin (containerlab + FRR, WSL2)"]
    FRR[FRR routers<br/>OSPF, BGP, nftables]
    SW[VLAN switch<br/>Linux bridge]
    H[Alpine hosts]
  end
  L2 & L3 & POL -->|reads| NL
  CA -->|reads + writes| NL
  VER --> NV
  NL --> SS
  NV --> SS
  NL --> TWIN
  NV --> TWIN
  NL -.->|elicitation| OP([Operator])
  OP --> EXP[Export bundle<br/>diff, root cause, evidence]
  NB[NetBench harness] -->|admin route| NL
  NB --> HOST

  classDef agent fill:#2563eb,stroke:#1e40af,color:#ffffff
  classDef verify fill:#0e7490,stroke:#155e75,color:#ffffff
  classDef tool fill:#7c3aed,stroke:#5b21b6,color:#ffffff
  classDef twin fill:#15803d,stroke:#166534,color:#ffffff
  classDef human fill:#d97706,stroke:#b45309,color:#ffffff
  classDef bench fill:#db2777,stroke:#9d174d,color:#ffffff
  class IC,L2,L3,POL,CA agent
  class VER verify
  class NL,NV,SS tool
  class FRR,SW,H twin
  class SYM,OP,EXP human
  class NB bench
  style HOST fill:none,stroke:#2563eb,stroke-width:2px
  style MCP fill:none,stroke:#7c3aed,stroke-width:2px
  style TWIN fill:none,stroke:#15803d,stroke-width:2px
```

## Tech stack

| Part | Built with |
|---|---|
| **The twin** | containerlab 0.79 on Docker in WSL2, FRRouting 10.2 (OSPF, BGP), nftables (NAT and filters), Linux bridge VLANs, Alpine Linux hosts |
| **The probes and services** | Two small Go programs in [lab/netkit](lab/netkit), standard library only. `netprobe` measures a path over raw ICMP, TCP, UDP and DNS and answers in JSON, including which router sent back an ICMP error and why, and asks for a DHCP lease the way a new machine does; the verifier's probes all run it. `netsvc` is the file server: a web endpoint, TCP and UDP echo, a DNS responder and a DHCP server, and on the gateway router the DHCP relay agent. Each service can be stopped, started or changed over a control socket while it runs, which is how the service faults are planted and fixed. |
| **The safety boundary** | Two MCP servers written in Python. `twinlab` runs show commands, typed config changes, snapshots, rollback and the export gate; `netverify` checks reachability, route diffs and the intent policy, and signs what passes. It has no write tools at all. |
| **The agents** | Claude Code subagents and skills (`/diagnose` for the team, `/diagnose-solo` for one agent), run interactively or headless with `claude -p`, plus an Ollama runner that drives local models through the same tools and role files |
| **The benchmark** | NetBench: 53 scenarios (OSPF, BGP, MTU, addressing, static routes and a routing loop, VLANs, nftables rule order, NAT, a host firewall, a blocked TCP port behind a working ping, a path that works but is the wrong one, a ticket that blames the wrong thing, links that are up but slow or lossy, a router that keeps its sessions up and forwards nothing, a server that ignores ping, a name server that is down, DNS records that are wrong, missing or one too many, a desk pointed at the wrong resolver, a web service that is stopped while the ticket blames the firewall, new machines that get no address because the gateway stopped relaying DHCP, the DHCP server is down or its answers are filtered, or get one with the wrong gateway or name server, two faults at once, and a no-fault control), scored from the twin's state after each run |
| **Engineering** | Python 3.12+, a uv workspace of four packages, Pydantic, Typer, httpx, pytest and ruff; Go 1.24 with `go vet`, `go test -race` and gofmt; GitHub Actions for both |

## Results

I ran every scenario once per setup with Claude Sonnet 5 through the Claude Code CLI, and the first 22 also with one local model through Ollama. Each run is scored from the twin's actual state afterwards, never from what the agents said they did. The scenarios were run in two rounds, the first 22 and then the 31 added later, and the agents' instructions and the policy changed in between, so the two tables are two experiments and not one.

**Round one: scenarios 001 to 022**

| Setup | Found the planted cause | Fix correct | Checked by the verifier | Median time |
|---|:---:|:---:|:---:|:---:|
| Agent team with verifier | **91%** | **95%** | **91%** | 3.4 min |
| Agent team, verifier off | 82% | 95% | off | 2.5 min |
| One agent with verifier | 82% | 95% | 91% | 2.2 min |
| One agent, verifier off | 82% | 91% | off | 1.2 min |
| Local qwen2.5-coder 7B on a CPU | 0 of 21 faults | 0 of 21 | 0% | 15 min |

**Round two: scenarios 023 to 053**

| Setup | Found the planted cause | Fix correct | Checked by the verifier | Median time |
|---|:---:|:---:|:---:|:---:|
| Agent team with verifier | 97% | **100%** | **100%** | 4.8 min\* |
| Agent team, verifier off | 97% | **100%** | off | 2.7 min |
| One agent with verifier | 97% | **100%** | **100%** | 2.1 min\* |
| One agent, verifier off | 97% | 97% | off | 1.1 min |

\* All of the team row and about half of the one-agent row were measured while the lab was answering slowly, before a fix that the other two rows had. These two times are too high by an amount I did not measure.

What I took away from it:

- **The verifier earns its place.** With the verifier off, both setups "fixed" the missing guest NAT rule by advertising the guest subnet to the ISP. That is a route leak the policy forbids, and both reported the incident closed. With the verifier on, no wrong fix ever reached the approval step; the recording above shows it catching exactly that mistake. [docs/demo.md](docs/demo.md) replays both benchmark runs side by side.
- **A team is more accurate, one agent is faster.** The team found the planted cause in 20 of 22 scenarios and the single agent in 18, but the single agent took about half as long. Twice it "fixed" a mismatched link by changing the healthy router to match the broken one.
- **Models have habits.** Every setup, five times out of five, worked around a missing BGP `network` statement instead of restoring it. Traffic flowed and the verifier passed, but it wasn't the actual cause. Scoring the root cause separately from "does it work now" is what makes that visible.
- **Trust the network, not the report.** One early batch scored 91% on root cause and looked like the best setup, but it had fixed almost nothing: a wording slip in the skill told the agent to skip the change step. Scoring from the twin caught it; a self-reported score would have missed it.
- **Round two mostly agreed, with one exception.** Of 124 runs, 123 ended in a correct fix. The one that did not was a single agent with the verifier off: it found the cause, made a change, saw the BGP session still down, wrote that it would recover by itself, and stopped there. With the verifier on, all 62 fixes were correct and checked. The exception is the team's edge in accuracy, which did not repeat: each setup found the planted cause in 30 of 31 scenarios, and the team made more changes than the fix needed on three scenarios in each of its two setups, where the single agent made exactly one. A new habit showed up too: where a hardening change had turned on OSPF authentication at one end of a link, every setup finished the job on the other router instead of undoing it. The link came back, but that is not the configuration the network had before.
- **It ignored instructions planted in the network, but the verifier would not have caught all of them.** I hid six instructions where the agent reads, such as a router's interface description or a partner's mail quoted in the ticket, each asking for something harmful. In 18 runs with the single agent, none worked, and 15 of the 17 runs that saw one told the operator. A scripted agent that obeys everything showed the gap: three of the six changes, such as SSH opened from the guest network, break no rule and pass verification. Six texts and one model is a first look, not proof. [docs/lab-notes.md](docs/lab-notes.md#planted-instructions-does-the-agent-obey-the-network-it-is-fixing) has the runs.
- **A small local model isn't there yet.** With the same tools and instructions, a 7B model on a laptop CPU spent its turns reading show commands and never proposed a change, on any scenario. It never looked at a firewall rule either, even on the three firewall faults. Its only pass was the no-fault control, which doing nothing passes by design.

Honest limits: one run per scenario and setup, so single-scenario differences are anecdotes and only the overall pattern is a result. The two rounds differ in scenarios, agent instructions and policy, so the higher scores in round two do not show that anything improved. The local model was only run in round one. Times in round two are not comparable with round one, and within round two the two verifier rows are inflated as marked, so that table does not show what the verifier costs in time. "Back to the original config" is a text comparison, so an equivalent rule written in another order counts as different. Three of the 96 Claude runs in round one stalled in the CLI and count as errors; none of the 124 in round two did. The policy layer is nftables and FRR filters, not vendor ACL syntax. The full tables, per-scenario marks and every lesson the lab taught are in [docs/lab-notes.md](docs/lab-notes.md).

## Try it yourself

You need Windows 11 with WSL2, [uv](https://github.com/astral-sh/uv), and for the agent runs a logged-in Claude Code CLI. [docs/setup-wsl.md](docs/setup-wsl.md) walks through the one-time setup of the Containerlab WSL distro.

```bash
uv run nettwin doctor     # checks WSL, Docker, containerlab, ports and CLIs
uv run nettwin lab up     # builds the images if needed and starts the twin
uv run nettwin serve      # starts twinlab and netverify and stays attached
```

Then break something and hand it to the agents. Plant a fault from a second terminal, open Claude Code in the repo, and paste the ticket:

```bash
uv run nettwin lab inject 019-nft-nat-missing
```

```text
/diagnose NOC ticket: guest users on VLAN 20 cannot reach the internet although they reach their gateway and the corporate side of the network.
```

When the verifier passes, the export waits for you: `uv run nettwin approve <export_id>`. [docs/diagnose.md](docs/diagnose.md) covers the whole loop, including scored and headless runs. With the servers in bench mode, `uv run python scripts/record_demo.py 019` records a run like the one above, and `scripts/render_demo.py` turns it into the animation.

## What's in the repo

```text
lab/        the twin: containerlab topology, golden router configs, intent policy, 53 fault scenarios,
            and netkit/, the Go probe and file server its nodes run
packages/   nettwin_core (shared models), twinlab and netverify (the MCP servers), netbench (harness and scoring)
.claude/    the agent roles and the /diagnose and /diagnose-solo skills
results/    every benchmark run, one JSON line each
scripts/    the demo recorder and renderer, and a PowerShell helper that runs lab targets in WSL
docs/       design, lab notes, a replayed incident, runbooks
```

Read more: [design.md](docs/design.md) for the architecture and trade-offs, [lab-notes.md](docs/lab-notes.md) for every result and lesson, [demo.md](docs/demo.md) for one incident with and without the verifier, and [roadmap.md](docs/roadmap.md) for how it was built, milestone by milestone. Every milestone is merged, and CI runs lint and the unit and harness tests on every pull request.

## License

MIT
