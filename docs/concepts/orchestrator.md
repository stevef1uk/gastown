# Orchestrator

The **orchestrator** is Gas Town's workflow finite-state machine (FSM). It coordinates
multi-role rig pipelines—Mayor kickoff through Architect, Planner, Polecat, and QA—in
a single explicit state machine instead of each agent independently discovering work
via mail, hooks, and patrol.

For implementation detail, see [Orchestrator (technical)](../design/orchestrator.md).

## Why the orchestrator exists

In the **legacy (autonomous) model**, many agents run in parallel. Each uses rich role
templates (`gt prime`, embedded `*.md.tmpl` files) and self-dispatches through:

- Hook beads and `gt sling`
- Mail and nudges
- Molecules and formulas

That works well for patrol and ad-hoc work, but rig delivery pipelines (SPEC → design →
plan → implement → QA) are easy to stall: the wrong agent picks up work, handoffs fail
under NATS transport, or an agent unhooks before the mayor is notified.

The orchestrator adds a **central coordinator** that answers one question at a time:
*which role owns the pipeline right now, and what should they do?*

## Session ownership and test planning

NATS session starts and stops are serialized across CLI, daemon, and orchestrator
processes using a per-town, per-session filesystem lock. A second start for a live
session returns `ErrSessionExists`. Exit cleanup removes a PID record only when it
still belongs to that process, so an old session cannot erase its replacement.
Already-running duplicate sessions require a clean shutdown/restart after upgrading.

Test plans cover every test-carrying delivery phase. Phases owning only dependency
manifests or lockfiles (such as `go.mod` or `package.json`) are setup-only: omit their
test-plan section and use the phase verification command. Missing test ownership in
such a phase is not an architecture failure. Tester and QA receive the same computed
phase lists. Tests may be declared files or conventional companions of required
source files; companions use the source bead. Assertions must still follow SPEC.

Planning validates the combined delivery-contract and plan dependency graph.
When only the plan introduces a defect, the workflow sends its exact diagnostic
to the Planner; canonical contract defects go to the Architect. Repeated review
failures remain bounded by the review-recovery policy.

Update authored templates and prompts in the source tree. Deploy them through the
normal install/config synchronization path; do not hand-edit a rig's generated
SPEC, architecture, plan, profile, or bead records to work around workflow errors.

## Mental model

| Term | Meaning |
|------|---------|
| **Workflow template** | YAML FSM definition (e.g. `rig-flow`) loaded from `{townRoot}/orchestrator/templates/` |
| **Workflow instance** | A running execution of a template (e.g. `wf-1`) with a current state |
| **State** | A node in the FSM: one `role`, optional `prompt_file`, `instructions`, and `transitions` keyed by outcome |
| **Orchestrated agent** | `gt-agent` started with `--orchestrated`; polls the orchestrator instead of `gatherWork()` |

At any moment, exactly **one role** matches the current state. Other agents poll and
receive *no task* until the FSM advances.

```mermaid
flowchart LR
  subgraph legacy [Legacy autonomous]
    UP1[gt up] --> AG1[gt-agent]
    AG1 --> PRIME[gt prime + role templates]
    AG1 --> WORK[hook / mail / nudges]
    MAYOR[Mayor] --> SLING[gt sling / beads]
  end
  subgraph orch [Orchestrator]
    UP2[gt up] --> ORCH[gt orchestrator run]
    UP2 --> AG2["gt-agent --orchestrated"]
    START["gt mayor workflow start"] --> ORCH
    AG2 --> FT[fetch_task via NATS]
    AG2 --> CT[complete_task]
  end
```

## Legacy vs orchestrator

| Concern | Legacy | Orchestrator |
|---------|--------|--------------|
| **System prompt** | `buildSystemPrompt` + role `*.md.tmpl` + `gt prime --hook` | Per-state `prompt_file` under `orchestrator/prompts/` + short orchestrator wrapper |
| **Work assignment** | Hook, mail, nudges, `gt sling` | `fetch_task`: match `agent_id` to `state.role` |
| **Pipeline definition** | Mayor template + `.beads/formulas/*.toml` | YAML in `orchestrator/templates/` (e.g. `rig-flow.yaml`) |
| **Who starts the pipeline** | Mayor slings / beads | `gt mayor workflow start` or optional auto-start on `gt up` |
| **State across restart** | Beads/mail persist | `{townRoot}/orchestrator/instances.json` |

The orchestrator **does not replace** town or rig beads, convoys, or molecules. It is the
**structured rig delivery pipeline** for a registered rig with SPEC, architecture, plan,
and implementation beads.

See [Molecules](molecules.md) for formula/wisp workflows used elsewhere. For coding/security/quality controls and how users customize them, see [Orchestration software engineering](../guides/orchestration-software-engineering.md).

## Quickstart: `rig-flow` / `req-flow` on `testgt2`

End-to-end example of a working orchestrator pipeline (Mayor → Analyst → Architect → Planner → Polecat → QA).
Assumes town root `~/gt`, rig `testgt2`, and `session_transport: "nats"` in `settings/config.json`.

Two pipeline templates are bundled:

| Template | Entry point | Typical flow |
|----------|-------------|--------------|
| **`rig-flow`** | Existing `SPEC.md` | Kickoff → Spec analysis/review → Design/review → Planning/review → Test plan/review → Setup → Implementation → Test review → QA → Phase advance |
| **`req-flow`** | Business `REQUIREMENTS.md` | Kickoff → Analysis (REQUIREMENTS→SPEC) → Spec review → Design/review → Planning/review → Test plan/review → Setup → Implementation → Test review → QA → Phase advance |

See [Workflow states](#workflow-states) for the full state model and recovery paths. For authoring specs, see [SPEC authoring](../guides/spec-authoring.md).

### 1. Install and bring the town up

```bash
cd /path/to/gastown
SKIP_UPDATE_CHECK=1 make install

cd ~/gt
gt down && gt up
gt orchestrator sync --update-changed
gt orchestrator status    # should show running + PID
```

**Optional (implementation phase):** on the polecat host, install [codeindex](https://github.com/scheidydude/codeindex) (`pip install codeindex`) so gt-agent can refresh `mayor/rig/codeindex.json` and inject blast-radius context per implement bead. For Go rigs, `go install golang.org/x/tools/cmd/goimports@latest` helps after native EDIT/WRITE. Set `GT_CODEINDEX=0` to disable. See your freeride `README.md` (**Polecat host tools**) or `internal/orchestrator/town/README.md`.

### 2. Start the workflow

```bash
gt mayor workflow start rig-flow --rig testgt2
gt mayor workflow status
# → wf-1  rig-flow  state=kickoff|design|…  status=running
```

Watch progression:

```bash
gt mayor workflow status
gt feed --plain                    # workflow_start / workflow_transition events
tail -f ~/gt/logs/orchestrator.log
```

Optional: **Agent console** (`gt-agent-console`, default `http://127.0.0.1:8091`) lists the orchestrator, rig agents (Architect, QA, Polecat pipeline), workflow badges on the active step, and tails each role’s `typescript` log. Override with `--port` / `--bind` or `GT_AGENT_CONSOLE_PORT` / `GT_AGENT_CONSOLE_BIND`.

### 3. Tail the right session per state

| State | Role in `gt status` | Tail |
|-------|---------------------|------|
| kickoff | mayor | `~/gt/mayor/typescript` |
| design | architect (per rig) | `~/gt/testgt2/architect/typescript` |
| planning | planner | `~/gt/planner/typescript` |
| project_setup | planner (same session as planning) | `~/gt/planner/typescript` |
| implementation | polecat (per rig) | `~/gt/testgt2/polecat/typescript` |
| qa_review | qa (per rig) | `~/gt/testgt2/qa/typescript` |

There is no separate “setup” agent row in `gt status`. FSM state `project_setup` is assigned to the **planner** role; use `gt mayor workflow status` to see `state=project_setup` while setup runs.

Do **not** use `~/gt/qa/typescript` for this rig — `fetch_task` expects `agent_id=testgt2/qa`.

### 4. Beads: town DB vs rig DB

`bd list` without `BEADS_DIR` shows **town HQ** beads (`hq-mayor`, patrol wisps). Implementation and QA use the **rig** database:

```bash
export BEADS_DIR=$HOME/gt/testgt2/.beads
cd ~/gt/testgt2/mayor/rig

bd list --status=open
# Filter by your profile's bead_title_contains (e.g. "Implement defender/")
bd list --status=open | grep 'Implement '
```

Only titles matching `bead_title_contains` from the rig workflow profile count for QA. Ignore open patrol / role beads (`te-testgt2-*`, etc.).

### 5. QA outcomes (what “done” means)

After Polecat reports `success` and Tester accepts `test_review`, the FSM moves to `qa_review`. QA runs read-only checks plus the active phase's verify command from the workflow profile (`qa_verify_command` or `python3 -m unittest <module>`).

On a test-review failure, the Tester names the affected test paths and owners in
the outcome summary. Diagnostic command output is not a repair-target list.
When the same planned test belongs to multiple phases, a repair also owned by
the active phase stays there; a genuinely earlier-phase-only repair may rewind.
For each named test the summary distinguishes `Test repair: <path>` (the test
needs repair) from `Implementation repair: <path>` (the test is correct but the
implementation fails). Named test repairs retain a baseline across retries and
restarts: the owner cannot close or complete with the test unchanged. If the
finding is mistaken, Polecat can report `plan_gap` with evidence rather than
make a cosmetic edit. Later-phase test findings are retained for that phase's
review.

On follow-up review, the Tester explains the finding and cites each repaired or
deferred test with `- Evidence: {"file":"<path>","line":<number>,"excerpt":"<exact source line>"}`
in `test-report.md`. The harness verifies that the line exists and matches;
the Tester remains responsible for judging whether the assertion actually
covers the requirement. A changed file or a passing test run is not proof of
adequate coverage. A test-review timeout retries review rather than sending an
unreviewed phase to implementation; repeated timeouts escalate to the Mayor and
eventually pause for diagnosis.

| Outcome | When to use |
|---------|-------------|
| `task_passed` | Verify command passed; **some** open implementation beads remain (more polecat work) |
| `all_passed` | Verify and review passed; **zero** open implementation beads → advance the delivery phase, or complete the workflow after the final phase |
| `failure` | Evidenced application/test defect → back to implementation with explicit repair targets |
| `architecture_failure` | Evidence shows the design contract needs correction → back to the architect |
| `verification_error` | Command, environment, or report prevented verification → retry QA without reopening implementation beads |

Example JSON (after commands have actually run):

```json
{"outcome":"task_passed","summary":"tests OK; 3 open implementation beads remain"}
```

`gt-agent` **rejects** `all_passed` if open implementation beads still exist, even when the model claims they are closed. Close remaining beads in implementation, then re-run QA with `all_passed`.

An application/test failure must identify the canonical active-phase beads that
own the actual defects, with supporting output or a concrete SPEC violation:

```json
{"outcome":"failure","summary":"Health endpoint returns the wrong status","repair_bead_ids":["te-abc"],"evidence":"backend/app/main.py: GET /api/health returned 500; expected 200"}
```

Use real IDs from the rig. Only `repair_bead_ids` authorizes targeted repair;
IDs in a closed-bead inventory, captured command output, or “do not reopen” prose
do not become repair targets. The agent asks QA to correct missing report fields
within its existing turn limit. An incomplete report after that limit, or an
invalid repair target, stays in QA as a reporting error so it cannot reopen
arbitrary completed work.

If verification never reached the checks, report the execution problem instead:

```json
{"outcome":"verification_error","summary":"The verifier shell terminated during process cleanup; Compose and HTTP checks did not run. Run the configured phase command directly."}
```

Run the configured command directly from `{rig}/mayor/rig`, without prepending
broad `pkill`, `killall`, or `fuser -k` cleanup. Compose and the managed server
wrapper handle their own process lifecycle. A prior manual server smoke does
not substitute for the required Compose verification.

Both `rig-flow` and `req-flow` configure `verification_error_limit: 3` on QA.
Consecutive execution/reporting errors, including turn and wall-clock timeouts,
retry `qa_review` and then pause with a diagnostic. Counts survive restarts.
Each execution retry requires fresh test/smoke verification, while retaining
unrelated completed review steps. A successful review or a valid defect report
resets the execution-error count.

### 6. Verify a healthy run

```bash
gt mayor workflow status
# current_state=completed  status=completed   (after all_passed)

export BEADS_DIR=$HOME/gt/testgt2/.beads
bd list --status=open
```

### 7. Reset and retry

**Rewind the FSM** (keeps the same `wf-*` id) when you deleted `architecture.md` / `plan.md` but the orchestrator already advanced:

```bash
rm -f testgt2/mayor/rig/architecture.md testgt2/mayor/rig/plan.md
gt orchestrator stop    # optional; reset works offline too
gt mayor workflow reset wf-1 --to design
gt orchestrator start
gt up --orchestrator-only
```

Use `--to kickoff` to run mayor kickoff again. Restart the orchestrator after `make install` so it exposes the `reset_workflow` MCP tool.

**Full rig reset** (remove workflow instances for that rig, beads, mail, worktree):

```bash
cd /path/to/gastown
bash scripts/reset-rig-orchestrator.sh --force
gt mayor workflow start rig-flow --rig testgt2
```

**List / delete workflow instances** (`orchestrator/instances.json`):

```bash
./scripts/list-workflows.sh
./scripts/delete-workflows.sh wf-2 --dry-run
./scripts/delete-workflows.sh --rig testgt2 -f   # stop orchestrator first
```

**Clear implementation beads only** (duplicate `Implementation …` tasks from planner retries; does not reset instances or the worktree). See [README — Clear duplicate implementation beads](../README.md#clear-duplicate-implementation-beads):

```bash
./scripts/clear-implementation-beads.sh --rig testgt2 --dry-run
./scripts/clear-implementation-beads.sh --rig testgt2
```

## Workflow validation and spec profile

Rig-flow guards (bead title prefix, required files, min sizes, test command) are **per rig**, not baked into prompts as a fixed example project. See [SPEC authoring](../guides/spec-authoring.md) for SPEC best practices.

### Multi-file SPEC bundles

`SPEC.md` can act as an index that refers to other local files. Gas Town discovers linked local markdown docs (and local HTML/HTM references such as mockups) within `mayor/rig`, BFS depth <= 2, cycle-safe. Supported references include standard markdown links and backticked local `.md/.html` paths. Agents receive a multi-document spec manifest so they can read the relevant linked files. See [SPEC authoring](../guides/spec-authoring.md#multi-file-specs-referring-to-other-files).

### Generate profile from SPEC

```bash
gt rig spec-index testgt2
# → testgt2/mayor/rig/.gastown/workflow-profile.json

gt rig spec-index testgt2 --force   # after SPEC.md changes
```

`gt rig add` and `gt rig adopt` run spec-index automatically when `SPEC.md` exists (best-effort; requires LLM endpoint). Set `GT_SKIP_SPEC_INDEX=1` to skip automatic indexing.

Example profile fields (also sent to `gt-agent` on `fetch_task` and substituted into prompts):

| Field | Purpose |
|-------|---------|
| `layout_root` | Top-level code directory under `mayor/rig/` (e.g. `defender`, `backend`) |
| `bead_title_contains` | Prefix for implementation beads (`Implement defender/…`) |
| `required_files` | Paths QA/polecat must respect |
| `spec_summary` | Short project description for architect/planner prompts |
| `min_architecture_bytes` / `min_plan_bytes` | Size guards for `architecture.md` / `plan.md` |
| `min_implementation_file_bytes` / `min_substantive_lines` | QA stub guard: rejects tiny/placeholder files under `layout_root` (language-agnostic) |
| `qa_verify_command` / `unittest_module` / `test_runner` | QA test invocation |

Town copy of `orchestrator/templates/rig-flow.yaml` has **placeholder** `validation:` defaults only; the running workflow merges **profile overrides template overrides defaults**.

Prompts under `orchestrator/prompts/rig-flow/` use `{{spec_summary}}`, `{{layout_root}}`, `{{required_files}}`, `{{bead_title_contains}}`, `{{min_architecture_bytes}}`, etc. — sync via `make install` or `gt orchestrator sync --update-changed`.

`gt-agent` applies merged validation for design, planning, implementation, and QA guards.

### State timeout (stuck planning recovery)

If a workflow step sits too long in one state, the orchestrator can fire a **`timeout`** transition (not the same as `failure`).

| Hook / field | Role |
|--------------|------|
| `state_timeout_seconds` | Wall-clock limit for the current state (seconds). Checked on each `fetch_task`. Implementation default is **7200** (2h). Override any state: `GT_STATE_TIMEOUT_SECONDS` (e.g. `3600` for faster paid models). |
| `on_timeout` | Named cleanup hooks run **before** the FSM advances (planning: `reset_planning_phase`). |
| `transitions.timeout` | Outcome key (e.g. `timeout: { to: planning }`). |
| `max_cmd_turns` | Per-invocation LLM turn cap; if exhausted and `timeout` is allowed, cleanup runs and outcome is `timeout` instead of `failure`. |

**Planning (rig-flow today):** limit is **1800s (30 min)**. On timeout, implement beads for the active phase are deleted, `plan.md` is removed, and canonical beads are recreated. The planner is sent back to `planning` with `pending_rework` describing the reset.

```bash
# Confirm timeout fired
tail -f ~/gt/logs/orchestrator.log   # "state timeout wf=… planning -> planning"
gt mayor workflow status wf-1
```

See [Orchestrator town README](../../internal/orchestrator/town/README.md#state-timeout-wall-clock--turn-budget) for maintainer details and YAML.

## Configuration

### Town settings (`~/gt/settings/config.json`)

```json
"orchestrator": {
  "default_workflow": "rig-flow",
  "auto_start": false
}
```

| Field | Meaning |
|-------|---------|
| `default_workflow` | Template id to start when `auto_start` is true (e.g. `rig-flow`) |
| `auto_start` | If true, `gt up` and `gt rig add` call `MaybeAutoStartWorkflow` when no active instance exists for that template/rig |

When `auto_start` is false (default), you must start a workflow explicitly:

```bash
gt mayor workflow start rig-flow --rig testgt2
```

Other town settings that affect orchestrated agents:

| Setting | Effect |
|---------|--------|
| `session_transport` | `nats` required for orchestrator MCP (`gt.orchestrator.mcp`) |
| `role_agents` | Which LLM/runtime each role uses (unchanged from legacy) |

### Town assets (templates + prompts)

Runtime files live under `{townRoot}/orchestrator/`:

```
orchestrator/
  templates/rig-flow.yaml      # SPEC-driven pipeline
  templates/req-flow.yaml      # Requirements-driven pipeline
  prompts/rig-flow/kickoff.md
  prompts/rig-flow/design.md
  prompts/req-flow/kickoff.md
  prompts/req-flow/analysis.md
  prompts/req-flow/spec_review.md
  ...
  instances.json          # persisted workflow state (Phase 2)
```

**Source of truth in gastown:** `internal/orchestrator/town/` — installed by `make install`,
`gt install`, or `gt orchestrator sync --update-changed`.

### Environment (optional)

| Variable | Default | Meaning |
|----------|---------|---------|
| `GT_ORCH_POLL_INTERVAL` | `15s` | Idle poll interval for `--orchestrated` agents |
| `GT_SESSION_TRANSPORT` | from settings | Town session transport (use `nats` with orchestrator) |

## Workflow states

The authoritative state graph is the template YAML:

- `internal/orchestrator/town/templates/rig-flow.yaml`
- `internal/orchestrator/town/templates/req-flow.yaml`

### rig-flow states

| State | Role | Purpose | Typical outcomes |
|-------|------|---------|------------------|
| `kickoff` | mayor | Verify rig/SPEC ready | `success`→`spec_analysis`, `failure`→`kickoff` |
| `spec_analysis` | analyst | Audit SPEC for blocking contradictions | `success`→`spec_review`, `failure`→`spec_analysis` |
| `spec_review` | qa | Vet findings; pause on genuine contradictions | `success`→`design`, `failure`→`spec_analysis`, `pause`→`spec_review` |
| `design` | architect | Create/amend `architecture.md` | `success`→`design_review`, `failure`→`design` |
| `design_review` | qa | Validate design against SPEC/profile | `success`→`planning`, `failure`→`design` |
| `planning` | planner | Create beads + `plan.md` | `success`→`plan_review`, `failure`→`planning`, `timeout`→`planning`, arch/dependency failures→`design`/`planning` |
| `plan_review` | qa | Verify beads match architecture/profile | `success`→`test_plan`, `failure`→`planning`, arch/dependency failures→`design`/`planning` |
| `review_recovery` | mayor | Diagnose repeated review rejection | routes to planner/architect/tester/implementation/qa rework, or `pause` |
| `test_plan` | tester | Write `TEST_PLAN.md` | `success`→`test_plan_review`, `failure`→`planning`, `architecture_failure`→`design` |
| `test_plan_review` | qa | Validate test plan coverage/IDs | `success`→`project_setup`, `failure`→`test_plan`, `architecture_failure`→`design` |
| `test_plan_rework` | tester | Rewrite test plan after gaps | `success`→`implementation`, `failure`→`test_plan_rework`, `architecture_failure`→`design` |
| `project_setup` | setup | Initialize toolchain/deps | `success`→`implementation`, `failure`→`project_setup`, arch/dependency failures→`design`/`planning` |
| `implementation` | polecat | Implement next bead, tests, close bead | `success`→`test_review`, `failure`→`planning`, `plan_gap`→`test_plan_rework`, `architecture_failure`→`design`, `checkpoint`/`timeout`→`implementation` |
| `test_review` | tester | Verify tests exist/assert/run; check conformance | `success`→`qa_review`, `failure`/`contract_mismatch`→`implementation`, `plan_gap`→`test_plan_rework`, `architecture_failure`→`design`, `timeout`→`test_review` |
| `qa_review` | qa | Static review + runtime smoke/verify | `task_passed`→`implementation`, `all_passed`→`advance_phase`, `failure`→`implementation`, `architecture_failure`→`design`, `verification_error`/`timeout`→`qa_review` |
| `advance_phase` | internal | Advance delivery phase or complete | `timeout`→`planning` (guard); normal path advances/completes |

`req-flow` is similar but starts with `analysis` (REQUIREMENTS→SPEC) before `spec_review`, and routes spec-review failure back to `analysis`.

## Recovery and guardrails

Recovery behavior is template-driven (`hooks`, `transitions`, `stuck_guard`, `rework_feedback`):

- **Review recovery:** `review_failure_limit` routes repeated review failures to `review_recovery`; mayor selects a targeted rework owner.
- **Verification errors:** QA `verification_error_limit` retries execution/reporting failures, then pauses/diagnoses instead of treating them as app defects.
- **No-progress guard:** states like `design`/`design_review`/`implementation` can pause after repeated no-progress attempts against unchanged effective artifacts.
- **Timeouts:** `state_timeout_seconds` + `on_timeout`/`on_state_timeout` run cleanup and transition via `timeout` (or recovery hook).
- **Checkpointing:** implementation may checkpoint and return to `implementation` with fresh context.
- **Pause/resume:** `spec_review` can `pause` for human SPEC clarification; resume by updating artifacts and resetting/restarting workflow as needed (`gt mayor workflow reset`, `gt orchestrator run/start`).

Use `gt mayor workflow status`, `gt feed --plain`, and `~/gt/logs/orchestrator.log` to diagnose stalls before manual edits.

## Which sessions to watch (pipeline on `testgt2`)

Pipeline agents use **orchestrated** `gt-agent` with rig-scoped `agent_id` where required.
Tail the **rig-scoped** session, not the town `hq-*` duplicate when a single rig is registered.

### rig-flow

| FSM state | Role | Session / log to tail | `fetch_task` agent_id |
|-----------|------|------------------------|------------------------|
| kickoff | mayor | `~/gt/mayor/typescript` | `mayor` |
| spec_analysis | analyst | `~/gt/testgt2/analyst/typescript` | `testgt2/analyst` |
| spec_review/design_review/plan_review/test_plan_review/qa_review | qa | `~/gt/testgt2/qa/typescript` | `testgt2/qa` |
| design | architect | `~/gt/testgt2/architect/typescript` | `testgt2/architect` |
| planning | planner | `~/gt/planner/typescript` | `planner` (town-level) |
| test_plan/test_plan_rework/test_review | tester | `~/gt/testgt2/tester/typescript` | `testgt2/tester` |
| project_setup | setup | `~/gt/testgt2/setup/typescript` | `testgt2/setup` |
| implementation | polecat | `~/gt/testgt2/polecat/typescript` | `testgt2/polecat` |
| review_recovery | mayor | `~/gt/mayor/typescript` | `mayor` |

### req-flow (additional/different states)

| FSM state | Role | Session / log to tail | `fetch_task` agent_id |
|-----------|------|------------------------|------------------------|
| analysis | analyst | `~/gt/testgt2/analyst/typescript` | `testgt2/analyst` |

Other req-flow states follow the same role/session mapping as rig-flow.

**Do not confuse with:**

| Path | Why it is wrong for pipeline workflows |
|------|------------------------------|
| `~/gt/qa/typescript` | Town `hq-qa`: `agent_id="qa"` — does **not** match when workflow has `rig: testgt2` |
| `~/gt/testgt2/polecats/*/typescript` | Legacy per-bead polecats (witness/sling); **not** the orchestrator implementation step |
| `~/gt/testgt2/mayor/rig/typescript` | Often refinery/legacy noise committed into the worktree — not the orchestrator polecat |

Orchestrator service log:

```bash
tail -f ~/gt/logs/orchestrator.log
```

## What agents do when orchestrated

**Pipeline roles** (mayor, architect, planner, polecat, qa) use orchestrator dispatch when
the service is running. They do **not** run legacy `gatherWork()` / `gt prime` patrol while idle.

1. **Poll** NATS (`gt.orchestrator.mcp`) for `fetch_task`
2. If **no task** — sleep (`GT_ORCH_POLL_INTERVAL`, default 15s). **No LLM call.**
3. If a task matches:
   - Load **system prompt** from `prompt_file` (e.g. `orchestrator/prompts/rig-flow/design.md`)
   - Run **CMD:** lines, then JSON `outcome` / `summary` when the step is done
   - Call `complete_task`; FSM advances if the outcome matches a transition key

**Patrol roles** (witness, refinery, mechanic, deacon) are **not** orchestrated — they keep
the legacy patrol loop even when the orchestrator is running.

## Operator commands

From town root (`~/gt`):

```bash
# Town + orchestrator service
gt up
gt orchestrator status
gt orchestrator sync --update-changed   # refresh templates/prompts from gastown binary

# Workflow lifecycle
gt mayor workflow start rig-flow --rig testgt2
gt mayor workflow status
gt mayor workflow status wf-1
gt mayor workflow complete wf-1 success   # manual advance if stuck
gt mayor workflow reset wf-1 --to design  # rewind FSM (e.g. after deleting architecture.md)

# Rig profile from SPEC
gt rig spec-index testgt2

# Observe
tail -f logs/orchestrator.log
```

`gt up --orchestrator-only` starts NATS, Dolt, daemon, orchestrator, and pipeline agents but skips legacy town `hq-architect` / `hq-qa` / `hq-polecat` when the orchestrator is running.

After gastown code changes:

```bash
gt down
cd /path/to/gastown && make install
cd ~/gt && gt up
gt orchestrator sync --update-changed
# Workflow persists in orchestrator/instances.json — use reset or a new start, not git, to rewind
```

## Example: `rig-flow` on `testgt2`

| State | Role | Main artifacts / actions |
|-------|------|---------------------------|
| kickoff | mayor | Rig registered, `testgt2/mayor/rig/SPEC.md` |
| design | architect | `architecture.md` (scope from SPEC + profile; no implementation code) |
| planning | planner | `plan.md` + `bd create` beads matching profile `bead_title_contains` |
| implementation | polecat (`testgt2/polecat`) | Claim/close one implementation bead under `layout_root/` |
| qa_review | qa (`testgt2/qa`) | Review; pass, explicit defect repair, design repair, or QA-only `verification_error` retry |

Template variables such as `{{rig}}` are substituted in prompts and instructions when the
workflow is started with `--rig testgt2`.

**Implementation success** requires `complete_task outcome=success` (polecat must actually
finish a bead). **Failure** on implementation loops in `implementation` (see `rig-flow.yaml`).

## Troubleshooting

### QA reports an execution error instead of an application defect

Read the workflow's pause reason and pending QA diagnostics:

```bash
gt mayor workflow status wf-1
```

Correct the command or environment (for example, remove a broad process-kill
preamble, use the rig worktree as cwd, or restore the required tool access).
Run the profile's actual phase verification from `{rig}/mayor/rig`; a permission
error or an aborted shell provides no evidence that application code is broken.

After correcting the cause:

```bash
gt mayor workflow resume wf-1
gt up
```

Resume preserves completed implementation and the persisted retry count. A
successful review resets that count; another execution error can pause the
workflow again immediately if it is already at the limit. Do not reset the
workflow, delete delivered files, or reopen beads merely to retry QA execution.

### Rig-flow stuck (daemon self-heal)

When a rig-flow pipeline stops making progress (same FSM state for a long time, flat implement
beads, polecat down during `implementation`, or `pending_rework` after a timeout), the **daemon
workflow stuck monitor** may repair it automatically on the 45s pipeline keepalive tick.

1. Confirm orchestrator and daemon are up: `gt orchestrator status`, `gt daemon status`.
2. Inspect workflow state:
   ```bash
   gt mayor workflow status
   cat ~/gt/orchestrator/instances.json
   ```
3. Watch daemon log for repairs:
   ```bash
   tail -f ~/gt/daemon/daemon.log | grep workflow-stuck
   ```
   A line like `[workflow-stuck] testgt3: repaired (...)` means sync-planning, bead prune, rig-bead
   fix, or `plan.md` Integration contract patch ran.

Manual equivalents if you need to force recovery immediately:

```bash
gt doctor --fix
gt rig sync-planning <rig> --force
gt up --orchestrator-only
```

Tune or disable the monitor with `GT_WORKFLOW_STUCK_*` env vars (see
[Orchestrator (technical) — Workflow stuck monitor](../design/orchestrator.md#workflow-stuck-monitor)).
Set `GT_WORKFLOW_STUCK_MONITOR=0` on the daemon process to turn it off.

Fingerprint state lives in `~/gt/orchestrator/workflow-stuck-state.json`.

### QA never gets a task (`ORCHESTRATED` only, no `Task wf=...`)

1. Confirm the workflow is in a QA-owned state (`spec_review`, `design_review`, `plan_review`, `test_plan_review`, or `qa_review`):
   ```bash
   gt mayor workflow status
   cat ~/gt/orchestrator/instances.json
   ```
2. If state is not QA-owned, tail the role that owns the current state. For implementation, tail `~/gt/<rig>/polecat/typescript`, not legacy `testgt2/polecats/*`.
3. Confirm the workflow `rig` matches the QA session (`testgt2/qa`, not town `hq-qa`).
4. If prompts/templates changed, run `gt orchestrator sync --update-changed` and restart orchestrator/QA session.
3. Confirm you tail **`testgt2/qa/typescript`**, not `~/gt/qa/typescript` (`agent_id` must be `testgt2/qa`).
4. In `logs/orchestrator.log`, look for:
   ```text
   Checking WF wf-1 state qa_review role qa against testgt2/qa
   ```
   If you only see `implementation role polecat against testgt2/qa`, the FSM is not in QA yet.

### Planner rejects commands / false success

- Do not use `gt bd add` — use `cd <rig>/mayor/rig && bd create --type task --title "..."`.
- Bead titles and file paths must match `workflow-profile.json` / `architecture.md`, not a generic example layout.

### Deleted architecture.md but FSM still at planning

Orchestrator state lives in `orchestrator/instances.json`, not git. Rewind:

```bash
gt mayor workflow reset wf-1 --to design
```

Then remove stale `plan.md` if present and `gt up --orchestrator-only`.

### Architect wrote wrong project (ignored SPEC)

Ensure `gt rig spec-index <rig>` ran and prompts are current (`make install`, `gt orchestrator sync --update-changed`). Design prompts are spec-driven (`{{spec_summary}}`); stale town copies of old FizzBuzz example prompts cause this.

### `gt up` reports daemon failed but daemon is running

Under heavy parallel startup, the daemon may need more than 300ms to acquire `daemon.lock`. Recent builds poll up to 3s (same as `gt daemon start`). Check `gt daemon status` and `gt daemon logs`.

### Deacon stuck stopped / crash loop

```bash
gt daemon clear-backoff deacon
gt deacon restart
```

With NATS transport, `gt status -v` uses PID files and process-tree checks (not tmux). A stale wrapper PID without a live `gt-agent` child is cleaned on the next heartbeat.

### Polecat stuck on `gt bd list -t`

- `gt bd` is **not** the beads CLI. Use bare `bd` from `{rig}/mayor/rig`.
- Orchestrator polecat is **`~/gt/polecat`**, not named polecats under `polecats/`.

### Workflow lost after orchestrator restart

Instances persist in `orchestrator/instances.json` and resume on `gt up` (see “resumed N active at …”). If missing, run `gt mayor workflow start rig-flow --rig <rig>` again.

### Wrong files committed to `testgt2` git remote

Orchestrator polecat should only commit under `{rig}/mayor/rig/` (ideally `backend/` only).
Avoid `git add .` (commits `typescript`, `.claude/`, etc.). Legacy sling polecats use separate
git branches under `origin/polecat/*` — distinct from `main`.

## Current limitations

- **QA outcome names** — use `task_passed` / `all_passed`, `failure` with explicit repair targets and evidence, `architecture_failure`, or `verification_error`. Partial aliases such as `success` / `fail` do not replace the required report fields.
- **Legacy polecats** — witness may still spawn per-bead polecats under `{rig}/polecats/`; paused from `gt up --restore` while `rig-flow` is active, but sling can still create work outside the FSM.
- **hq duplicate sessions** — with one rig, town `hq-architect` / `hq-qa` are skipped; with zero rigs they would still start.
- **Not Cursor IDE MCP** — orchestrator uses NATS JSON-RPC for `gt-agent`, not Claude/Cursor `mcpServers`.

## Related reading

- [Orchestrator (technical)](../design/orchestrator.md)
- [Gas Town Architecture](../design/architecture.md)
- [Molecules](molecules.md)
- [Overview](../overview.md)

## Monitoring execution limits

Run `gt feed` to see workflow dollar values and reserved tokens beneath each
workflow. The feed refreshes every 10 seconds. At 80% it marks a token limit as
near exhaustion; at 100% it marks the limit reached. A new request can be
rejected earlier when its token reservation would exceed the remaining allowance.
The pause reason remains visible beneath a paused workflow.

The Gastown token limit is configured in the **agent process environment**:
`GT_WORKFLOW_MAX_LLM_TOKENS` (default 20000000). Reserved tokens are conservative
admission reservations, not provider-billed tokens. New admissions persist their
enforcing limit in the ledger. When an agent restarts with the variable unset, it
continues using that workflow's recorded limit; an explicit environment value
overrides it. A per-workflow token override set by
`gt mayor workflow budget --tokens` takes precedence. Older rows display the
feed's local/default limit and are marked `(local limits)`.

### Restarting without creating a shadow Beads database

Managed-town `gt` commands configure the canonical Dolt connection and disable
Beads auto-start, including read-only commands such as `gt feed`. `gt up` applies
the same policy before any Beads operation. It starts and verifies the canonical Dolt server and updates
connection metadata before resetting notification state or starting the daemon,
orchestrator, and agents. If database readiness or ownership verification fails,
startup stops before those dependent services start. Both Beads port environment
spellings are set to the managed port, preventing a stale higher-priority port from
redirecting children after a restart.

A missing-prefix error does not necessarily mean records were deleted: an agent
may have reached an automatically created shadow server. Check server ownership and
the canonical database before reinitializing anything. The schema regression test
(`make test-beads-schema`) includes a server down/up cycle and verifies that the
prefix and issue survive, and that Beads cannot auto-start while managed Dolt is down.

### Feed log rotation and smoke-test cleanup

The event panel follows `.events.jsonl` across file replacement and truncation,
including town restarts. It reopens a replaced file and suppresses retained history
already displayed. Reopening `gt feed` also reconnects an older feed binary to the
current log; restarting the workflow is unnecessary.

Verification commands run in their own process group. If the shell exits while a
background child still holds stdout/stderr open (common with `go run`), the command
runner bounds pipe draining to two seconds and cleans the remaining process group.
It preserves the shell's exit result: cleanup cannot turn a failed verification into
a success. This avoids waiting for the whole command timeout after a smoke probe
has already completed.
