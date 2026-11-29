# Orchestration Software Engineering

This guide explains the software-engineering controls in Gas Town's orchestrated workflows: how coding standards, security standards, and quality gates are defined, enforced, and customized by users.

![Gas Town Workflow Concept Infographic](../design/pictures/gastown_workflow_concept_infographic.jpg)

## Workflow at a Glance

The infographic summarizes three layers:

| Layer | What it represents | Where to configure |
|-------|--------------------|--------------------|
| **Customization & governance** | Coding standards/linters, security & compliance policies, workflow formulas/stack profiles/prompts/rules | `STANDARDS.md`, `SECURITY_STANDARDS.md`, `standards/*.md`, prompt files, template YAML |
| **Core autonomous workflow pipeline** | Analysis → Architecture/Design → Planning & Task Tracking → Implementation → Automated Verification → Acceptance/QA, with Mayor recovery/self-healing feedback | `rig-flow.yaml` / `req-flow.yaml`, role prompts, orchestrator state machine |
| **Delivery & assurance** | Release artifacts, requirements traceability (RTM), passing E2E/test suite, clean git delivery | QA/test gates, RTM/verification artifacts, git/PR workflow |

![Gas Town Workflow Extensions Architecture](../design/pictures/gastown_workflow_extensions_architecture.jpg)

## Overview

Gas Town's orchestrator runs rig delivery as a deterministic FSM (`rig-flow` / `req-flow`). Software engineering quality is enforced at multiple layers:

| Layer | What it controls | Where defined | How users change it |
|-------|------------------|---------------|---------------------|
| **Coding standards** | Language/stack coding conventions injected into implementation agents | `internal/orchestrator/town/standards/*.md` (source), `{townRoot}/orchestrator/standards/*.md` (installed) | Edit source + rebuild/reinstall, or edit installed town copy (overwritten on reinstall) |
| **Rig standards** | Architecture/testing/prompt/workflow conventions for all rigs | `internal/orchestrator/town/STANDARDS.md` (source), `{townRoot}/orchestrator/STANDARDS.md` (installed) | Same as above; keep source authoritative |
| **Security standards** | Secret/credential handling rules and scanner expectations | `internal/orchestrator/town/SECURITY_STANDARDS.md` (source), `{townRoot}/orchestrator/SECURITY_STANDARDS.md` (installed) | Same as above |
| **Deterministic security scan** | Blocks QA pass when likely secrets are found | `internal/orchestrator/security_scan.go` + QA artifact hooks | Change scanner code/patterns in source; use `allow-secret: <reason>` for justified fixtures |
| **Workflow quality gates** | Review limits, verification retries, no-progress guards, timeouts, recovery routing | `internal/orchestrator/town/templates/rig-flow.yaml`, `req-flow.yaml` | Edit template YAML hooks/transitions, then `gt orchestrator sync --update-changed` / reinstall |
| **Per-rig validation profile** | Required files, layout root, verify commands, phase scope, min sizes | `{rig}/mayor/rig/.gastown/workflow-profile.json` generated from SPEC/architecture | Update SPEC/architecture and run `gt rig spec-index <rig> --force`; edit JSON only for deliberate overrides |
| **Agent prompts** | Role-specific instructions and output contracts | `internal/orchestrator/town/prompts/rig-flow/*.md` (and req-flow variants) | Edit prompt files in source; sync to town; avoid hardcoding behavior in Go when YAML/prompt can express it |

## Coding Standards

### Stack-specific standards

Stack standards live in `internal/orchestrator/town/standards/` and are installed to `{townRoot}/orchestrator/standards/`. Current files include:

- `go.md` — Go package/layout, errors/context, concurrency, testing.
- `python.md` — Python typing/models, layout/imports, FastAPI/testing conventions.
- `typescript.md` — TS/JS/web DOM contracts, React/Next typing, frontend test setup.
- `sql.md` — idempotent DDL, constraints, parameterized queries.
- `docker.md` — real runtime containers, deterministic builds, compose alignment.

The orchestrator injects these through the `coding_standards` prompt context (`internal/orchestrator/prompt_context.go` → `FormatCodingStandardsBlock` in `internal/orchestrator/coding_standards.go`) during implementation. Standards are selected based on the active delivery phase/bead technology so agents get relevant guidance.

### Rig-wide STANDARDS.md

`internal/orchestrator/town/STANDARDS.md` defines cross-cutting conventions: architecture requirement IDs, delivery phase mapping, path discipline, HTTP/store contract fidelity, TDD/testing expectations, and prompt/workflow discipline.

Agents are instructed to read it from the installed town location:

```bash
cat {town_root}/orchestrator/STANDARDS.md
```

## Security Standards and Scanning

### SECURITY_STANDARDS.md

`internal/orchestrator/town/SECURITY_STANDARDS.md` documents the security policy and scanner behavior. It is installed to `{townRoot}/orchestrator/SECURITY_STANDARDS.md`.

Key rules:

- Never commit real credentials; use env vars/secret managers.
- Use reserved/example fixtures (e.g. `example.com`, NANP 555-01xx fiction numbers).
- For a justified fixture that looks like a secret, add `allow-secret: <reason>` on the same line.

### Deterministic secret scan

The QA path runs a deterministic secret scan (`internal/orchestrator/security_scan.go`). High-signal patterns include private keys, AWS keys, GitHub/Slack/Google tokens, JWT-like strings, and secret assignment patterns. The scanner skips common false-positive contexts (placeholders, lockfiles, binaries/large files, common vendor/build dirs) and honors `allow-secret`.

If findings are present, QA `all_passed`/`task_passed` outcomes are rejected until resolved or explicitly allow-marked with a reason.

## Code Quality and Verification Gates

Quality is enforced by workflow state transitions, artifact guards, and review policies—not just by model judgment.

### Artifact and contract validation

- **Design/planning/test-plan guards** validate required artifacts, minimum sizes, required sections/IDs, and path/contract alignment.
- **Workflow profile validation** catches layout drift, missing required files, invalid verify commands, wildcard paths, and phase/ownership inconsistencies.
- **Implementation completion contract** uses disk artifacts and verification evidence; missing/invalid artifacts can reopen work, while unchanged evidence can survive restart.

### QA verification outcomes

QA uses explicit outcomes with different semantics:

| Outcome | Meaning | Typical transition |
|---------|---------|--------------------|
| `task_passed` | Verification passed but more phase/work remains | back to implementation |
| `all_passed` | Phase/work complete and verification passed | advance phase / complete |
| `failure` | Evidenced application/test defect; includes repair targets/evidence | back to implementation |
| `architecture_failure` | Design/SPEC contract is wrong | back to design |
| `verification_error` | Command/environment/reporting prevented verification | retry QA (bounded) |
| `timeout` | State timeout/turn budget handling | retry/recover per template |

### Bounded recovery

Templates configure guardrails in YAML hooks:

- `review_failure_limit` + `review_recovery_state` — bounds repeated review rejection and routes to Mayor recovery.
- `verification_error_limit` — bounds QA execution/reporting failures before pause/diagnosis.
- `no_progress_limit` + `progress_files` — pauses when repeated attempts make no effective progress.
- `state_timeout_seconds`, `on_timeout`, `on_state_timeout` — recovers stalled states with cleanup hooks.
- `max_cmd_turns`, `execution_batch_size`, `checkpoint` — bounds agent context/turn growth and enables checkpointed implementation.

These are configured per state in `rig-flow.yaml` / `req-flow.yaml` and interpreted by the orchestrator/agent runtime.

## How Users Change Standards

### 1. Change town-wide standards/prompts/templates (source-controlled)

Edit files in the gastown repo:

```text
internal/orchestrator/town/STANDARDS.md
internal/orchestrator/town/SECURITY_STANDARDS.md
internal/orchestrator/town/standards/*.md
internal/orchestrator/town/prompts/rig-flow/*.md
internal/orchestrator/town/templates/rig-flow.yaml
internal/orchestrator/town/templates/req-flow.yaml
```

Then propagate to a town:

```bash
# from gastown checkout
make install
# or in town
gt orchestrator sync --update-changed
```

Installed town copies under `{townRoot}/orchestrator/` are refreshed by install/sync flows; direct edits there can be overwritten on reinstall. Prefer changing source.

### 2. Change per-rig behavior

Update the rig's `SPEC.md` / `architecture.md`, then regenerate the workflow profile:

```bash
gt rig spec-index <rig> --force
```

Inspect `{rig}/mayor/rig/.gastown/workflow-profile.json` for required files, layout root, verify commands, and phase settings. Use profile edits sparingly; prefer fixing SPEC/architecture so generated profile stays authoritative.

### 3. Change enforcement logic

For deterministic enforcement (scanner patterns, artifact validators, transition guards), change Go code in `internal/orchestrator/` and `cmd/gt-agent/`, add tests, and rebuild/install. Prefer YAML/prompt/profile configuration when possible; use Go for invariants that must be deterministic.

## Practical Checklist

Before starting a rig-flow:

- [ ] `SPEC.md` is concrete, phase-scoped, and has exact paths/commands.
- [ ] `gt rig spec-index <rig> --force` has been run after SPEC changes.
- [ ] `{townRoot}/orchestrator/STANDARDS.md` and `SECURITY_STANDARDS.md` reflect your team policy.
- [ ] Stack standards in `{townRoot}/orchestrator/standards/` match the technologies you use.
- [ ] Workflow template hooks/limits are appropriate for your model/runtime.
- [ ] QA verify commands are executable from the rig worktree and prove the phase's real acceptance criteria.

## Related Docs

- [Orchestrator concept](../concepts/orchestrator.md)
- [SPEC authoring](spec-authoring.md)
- [Workflow profile](../workflow-profile.md)
- [Orchestrator design](../design/orchestrator.md)
- [Platform re-architecture](../concepts/platform-rearchitecture.md)
- [Town orchestrator assets README](../../internal/orchestrator/town/README.md)
