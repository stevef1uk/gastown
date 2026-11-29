# SPEC.md Authoring Guide

How to write a `SPEC.md` that Gas Town's orchestrator can turn into a reliable `rig-flow` delivery.

## Where SPEC.md Lives

For a rig registered in a Gas Town town, the orchestrator reads:

```text
~/gt/<rig>/mayor/rig/SPEC.md
```

`req-flow` starts from `REQUIREMENTS.md` and has the Analyst produce `SPEC.md`; `rig-flow` starts from an existing `SPEC.md`.

## Core Principles

- **Be concrete and testable.** Every requirement should be verifiable by code, tests, or an observable runtime check.
- **Declare scope explicitly.** List files, routes, commands, data models, and phase boundaries; avoid "etc." or implied behavior.
- **Keep one source of truth.** Do not duplicate the same contract in conflicting forms. If you split content into multiple files, make `SPEC.md` the index and keep linked docs consistent.
- **Write for agents.** The Architect, Planner, Polecat, Tester, and QA read the spec literally. Prefer tables, exact paths, exact commands, and explicit IDs.
- **Separate requirements from implementation guesses.** Specify what must be true; let architecture decide how, unless the how is a real constraint.

## Recommended Structure

A good SPEC is usually organized so each downstream role can find what it needs:

| Section | What to include | Primary consumer |
|---------|------------------|------------------|
| Overview / goals | Problem, users, non-goals, success criteria | Architect, QA |
| Technical stack | Language/runtime, frameworks, allowed dependencies | Architect, Setup |
| Directory / file layout | Concrete repo-relative paths under the layout root | Spec index, Architect, Planner |
| Data model / state | Entities, schemas, storage, invariants | Architect, Polecat, Tester |
| Interfaces / API | HTTP routes, CLI commands, request/response shapes, errors | Architect, Polecat, QA |
| Delivery phases | Phase IDs, titles, deliverables, dependencies, exit criteria | Spec index, Planner, QA |
| Testing / verification | Unit/integration/UI/E2E expectations, exact verify commands | Tester, QA |
| Runtime / operations | Ports, env vars, start/stop commands, seed data | Setup, QA |
| Non-functional requirements | Security, performance, compatibility, accessibility | Architect, Tester, QA |

Use stable requirement IDs (`REQ-1`, `AUTH-2`, etc.) when possible. Test plans and QA findings are easier to trace when requirements have IDs.

## File Layout and Paths

- Put implementation paths under a clear layout root (for example `backend/`, `app/`, or `.`).
- Use concrete literal file paths. Avoid wildcards like `test_*.py` in required-file lists.
- If a directory contains files that will be delivered, enumerate the important files explicitly.
- Keep paths consistent everywhere in the spec. Contradictory paths/ports/commands cause review failures.

## Delivery Phases

If the project is larger than a single pass, define explicit delivery phases. Each phase should have:

- **ID and title** — stable identifier used in planning and QA.
- **Scope** — requirement IDs or capabilities included.
- **Required files/deliverables** — concrete paths owned by the phase.
- **Dependencies** — earlier phases or external prerequisites.
- **Verification** — exact command(s) that prove the phase is done.
- **Exit criteria** — observable behavior, not just "code exists".

Phase verification should match the phase's scope. Do not require a full-app build from a phase that only delivers a schema; do not accept a compile-only check for a phase that promises runtime behavior.

## Multi-File SPECs (Referring to Other Files)

`SPEC.md` can be the index for a small spec bundle. Gas Town loads `SPEC.md` and discovers linked local spec documents, then injects a **Multi-Document Specification Index** into agent prompts.

### Supported references

- **Standard markdown links:** `[Backend API](docs/specs/backend.md)`
- **Backticked local doc paths:** ``See `docs/TECH_STACK.md` for stack details.``

Supported linked doc extensions are `.md` / `.MD`. Local HTML/HTM references (for example mockups) are also discovered as reference files.

### Discovery rules

- Root spec: `SPEC.md`, or fallback `docs/spec.md` / `docs/SPEC.md`.
- Search is BFS from the root, **depth <= 2**.
- Links are resolved relative to the linking document, then relative to `mayor/rig`.
- Discovery is **bounded to `mayor/rig`**; external URLs and paths outside the rig are ignored.
- Traversal is cycle-safe.
- Generated workflow artifacts at rig root are excluded from bundle docs (`architecture.md`, `plan.md`, `TEST_PLAN.md`, `REQUIREMENTS.md`, `README.md`, etc.).

### Good multi-file layout

```text
mayor/rig/
  SPEC.md                  # index: goals, phases, cross-cutting constraints
  docs/
    TECH_STACK.md          # stack and tooling constraints
    specs/
      backend.md           # API/data model details
      frontend.md          # UI/routes/components
    mockups/
      dashboard.html       # optional reference artifact
```

Example `SPEC.md` index fragment:

```md
# My App SPEC

## Documents
- [Backend](docs/specs/backend.md)
- [Frontend](docs/specs/frontend.md)
- Stack: `docs/TECH_STACK.md`
- Mockup: `docs/mockups/dashboard.html`

## Delivery phases
...
```

### Multi-file best practices

- Keep `SPEC.md` as the **entrypoint/index** with global goals, phase map, and cross-cutting constraints.
- Put area details in linked docs, but avoid contradictory duplicates.
- Use stable requirement IDs across files (`BACKEND-1`, `UI-3`) and reference them from the phase map.
- Link only files that should be authoritative for implementation. Draft scratch notes can confuse agents.
- Keep linked docs small and focused; huge generated docs reduce signal.

## Workflow Profile and Validation

After writing or changing `SPEC.md`, refresh the derived workflow profile:

```bash
gt rig spec-index <rig> --force
```

This writes:

```text
<rig>/mayor/rig/.gastown/workflow-profile.json
```

The profile carries derived validation inputs (layout root, required files, verify commands, phase metadata, etc.). It is generated from SPEC/architecture context; it is not a substitute for a clear SPEC.

`gt rig add` / `gt rig adopt` run spec indexing automatically when `SPEC.md` exists (best-effort; can be skipped with `GT_SKIP_SPEC_INDEX=1`).

## Common Pitfalls

| Pitfall | Why it hurts | Do instead |
|---------|--------------|------------|
| Vague requirements ("fast", "user-friendly") | Not testable | Give measurable or observable criteria |
| Missing file paths | Planner/QA cannot validate coverage | Enumerate concrete required files |
| Conflicting ports/commands/routes | Causes design/QA churn | Keep one canonical value and reuse it |
| Wildcard required files | Rejected or ambiguous ownership | Use literal paths |
| Phase verifies wrong thing | False green/red signal | Match verify command to phase deliverables |
| Hidden dependencies across phases | Blocked implementation/review | Declare `depends_on` / prerequisite files |
| Putting authoritative detail only in chat | Agents read repo files, not chat | Put it in SPEC or linked spec docs |

## Related Docs

- [Orchestrator concept](../concepts/orchestrator.md) — pipeline model, states, recovery, and commands
- [Orchestration software engineering](orchestration-software-engineering.md) — coding/security/quality standards and gates
- [Workflow profile](../workflow-profile.md) — how SPEC/layout/profile authority is derived
- [Orchestrator design](../design/orchestrator.md) — technical FSM/template details
