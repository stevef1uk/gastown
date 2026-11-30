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

## Core Commands

| Command | Purpose |
|---------|---------|
| `gt up` / `gt down` | Start/stop town services |
| `gt orchestrator status` / `sync` | Orchestrator process and template/prompt sync |
| `gt mayor workflow start\|status\|reset` | Manage workflow instances |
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
