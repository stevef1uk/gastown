# Gas Town Orchestrator (Freeride Fork)

![Gas Town Workflow Concept Infographic](docs/design/pictures/gastown_workflow_concept_infographic.jpg)

A deterministic, multi-agent software delivery fork of [Gas Town](https://github.com/steveyegge/gastown). This fork focuses on **orchestrated rig workflows** (FSM-driven), **Freeride-backed model routing**, and **delivery assurance** (quality gates, RTM, auditable artifacts) rather than the legacy tmux-centric autonomous model.

## What This Fork Adds

- **Deterministic workflow FSM**: `rig-flow` and `req-flow` templates drive Analysis → Design → Planning → Setup → Implementation → Test Review → QA → Phase Advance.
- **Orchestrated agent runtime**: `gt-agent --orchestrated` polls NATS for workflow tasks; `gt orchestrator` owns state/transitions.
- **Freeride integration**: OpenAI-compatible proxy for model routing/fallbacks across providers, with config-driven model policy and health checks.
- **Quality gates & recovery**: review limits, verification error limits, no-progress guards, timeouts, checkpoint/rework routing, and Mayor recovery.
- **Software engineering controls**: coding/security standards, deterministic secret scanning, artifact/profile validation, and per-rig workflow profiles.
- **Requirements Traceability Matrix (RTM)**: `gt rig rtm` correlates SPEC/TEST_PLAN/beads/tests into terminal/Markdown/HTML/JSON reports with audit mode.

## What's cool?

Capabilities below are present in the codebase; treat this as a feature tour, not a test report.

- **Cost and token control**
  - **Generated-code cache** (`internal/orchestrator/code_cache.go`): stores each generated file with an MD5 and validated flag, so unchanged, already-validated output is not regenerated.
  - **Hard budgets** (`internal/orchestrator/execution_budget.go`): per-workflow and per-rig token/dollar limits (including the `$5` / `$25` and `60M` token ceilings shown in the TUI). Reservations are never refunded on errors, so the ledger can only over-count, never under-count.
  - **Incremental edits only**: full-file overwrites of files larger than 4 KB are rejected; agents must patch instead of rewriting.
  - **Optional `codeindex` integration**: gives agents targeted code context instead of whole files; enabled automatically when the binary is in `PATH`.
- **Quality and safety**
  - **Separate roles**: analyst, architect, planner, tester, polecat (implementer), and QA review each other's work.
  - **Write guards and deterministic checks**: Go syntax and compile checks, stub detection, import/module fixes, port/dev-server preflight, runtime smoke tests, and HTTP endpoint probes.
  - **Secret scanning** (`internal/orchestrator/security_scan.go`): flags likely secrets in rig code.
  - **Test-plan and requirements traceability**: `gt rig rtm` shows a requirements traceability matrix for SPEC → beads → tests, with audit mode for gaps.
- **Specs and models**
  - **Multi-document spec bundles** (`internal/orchestrator/spec_bundle.go`): `SPEC.md` can link to other files, such as `docs/specs/backend.md`, and they are loaded as one spec.
  - **Per-role model config** with an LLM judge that tolerates `<think>` tags from models such as DeepSeek and Qwen.
  - **Self-learning & recursive workflow improvement**:
    - *Level 1 (automatic)* (`internal/orchestrator/polecat_learnings.go`): the implementer automatically captures concise rules from `LEARN:` directives, verification fixes, and QA rework into project/town stores with hit counts so it avoids repeating mistakes.
    - *Level 2 (eval-gated, on-demand)* (`internal/orchestrator/evolution/`, `self-improve.yaml`): `gt orchestrator evolve` mines `.events.jsonl` rework hotspots and high-hit Level 1 learnings, validates prompt/standard edits against strict allowlist and byte-budget guardrails, runs baseline-vs-candidate fixture evals via `internal/llm` + `models.json`, and promotes passing changes on an `evolve/...` branch for human PR review.
- **Resilience**
  - **Stuck-workflow detection and repair**: finds stalled rigs and applies deterministic repair steps.
  - **Pause, resume, and reset to an earlier state** (`gt mayor workflow pause|resume|reset`), plus timeouts and heartbeats.
  - **Dolt reliability handling** and respawn of crashed pipeline agents.

## Quick Start (Orchestrator + Freeride)

### 1. Prerequisites

- Go, Git, Docker (for NATS), Dolt, Python 3 (for common rig tests)
- Freeride repo with API keys in `.env`
- Gas Town submodule/binaries installed (`gt`, `gt-agent`)

### 2. Start Freeride

```bash
# from freeride repo
cp .env.template .env   # fill provider keys
./freeride --debug > freeride_live.log 2>&1 &
curl -s http://localhost:11434/v1/models | head
```

### 3. Start Gas Town town

```bash
# build/install gt binaries from gastown checkout as needed
cd ~/gt
gt up --orchestrator-only
gt orchestrator status
```

### 4. Run a workflow

```bash
# rig-flow: requires SPEC.md
gt mayor workflow start rig-flow --rig <rig>
gt mayor workflow status

# req-flow: requires REQUIREMENTS.md
gt mayor workflow start req-flow --rig <rig>
```

### 5. Generate RTM

```bash
gt rig rtm <rig> --summary
gt rig rtm <rig> --web      # writes <rig>/mayor/rig/rtm.html
gt rig rtm <rig> --audit    # exit non-zero on gaps/failures
```

### 6. Workflow Self-Improvement (Level 2)

Level 1 (`polecat_learnings`) runs automatically during workflows. Level 2 (`self-improve`) is on-demand and PR-gated (never auto-merges or modifies Go code):

```bash
# Mine rework hotspots and high-hit learnings ready to graduate into standards
gt orchestrator evolve mine --window-days 0

# Validate a candidate prompt/standard diff (allowlist + byte budgets, no LLM calls)
gt orchestrator evolve check-diff

# Run baseline vs. candidate fixture evals using internal/llm + models.json
gt orchestrator evolve eval --repeat 2 --output .gastown/evolution-scorecard.md
```

## Core Commands

| Command | Purpose |
|---------|---------|
| `gt up` / `gt down` | Start/stop town services |
| `gt up --orchestrator-only` | Start town services needed by the orchestrator |
| `gt orchestrator status` / `sync` | Orchestrator process and template/prompt sync |
| `gt orchestrator evolve mine\|check-diff\|eval` | Level 2 workflow self-improvement mining, guardrails, and A/B eval gate |
| `gt mayor workflow start\|status\|pause\|resume\|reset` | Manage workflow instances |
| `gt feed [--problems --convoys --plain --since 5m]` | Real-time event/agent activity feed, including stuck-agent problems view |
| `gt rig spec-index <rig> --force` | Regenerate `.gastown/workflow-profile.json` from SPEC |
| `gt rig rtm <rig> [--summary --web --audit --json -o ...]` | Requirements traceability/reporting |
| `./freeride -check-models` | Verify Freeride `models.yaml` model IDs still exist |

## Documentation

### Orchestration & Delivery

- [Orchestrator concept](docs/concepts/orchestrator.md) — FSM model, states, recovery, operator commands
- [SPEC authoring](docs/guides/spec-authoring.md) — SPEC best practices, including multi-file spec bundles
- [Orchestration software engineering](docs/guides/orchestration-software-engineering.md) — coding/security/quality standards and gates
- [Workflow profile](docs/workflow-profile.md) — spec/profile authority and validation
- [Orchestrator design](docs/design/orchestrator.md) — technical implementation details
- [Workflow self-improvement (Level 2)](docs/design/workflow-self-improvement.md) — eval-gated prompt and coding standard evolution
- [Town orchestrator assets](internal/orchestrator/town/README.md) — templates/prompts/hooks/states

### Freeride Integration

- [Freeride with Gas Town](docs/guides/freeride-gastown.md) — setup, config, model health checks, troubleshooting
- [Freeride repo](https://github.com/stevef1uk/freeride) — proxy source, `.env`/`models.yaml`, provider routing

### Architecture & Background

- [Platform re-architecture](docs/concepts/platform-rearchitecture.md)
- [Workflow overview](docs/concepts/workflow-overview.md)
- [Continuous agent learning](docs/concepts/continuous-agent-learning.md)

### Legacy Gas Town

This fork intentionally de-emphasizes legacy tmux/autonomous Gas Town docs in the main README. The previous README content is preserved at:

- [Legacy Gas Town documentation](docs/legacy-gastown.md)

## Status / Scope Notes

- This is a **fork** with substantial orchestrator/runtime changes; behavior may differ from upstream Gas Town.
- For legacy commands/concepts (mail/nudge/convoy/tmux-era flows), use the legacy doc above and upstream references as needed.
- Prefer the orchestrator docs in this repo for current workflow behavior.
