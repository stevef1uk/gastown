# Level 2 Workflow Self-Improvement: Eval-Gated Prompt & Standard Evolution

## Problem

Gas Town's orchestrator already implements **Level 1** self-learning (`polecat_learnings` in `docs/design/polecat-standards-and-learnings.md`): individual agents capture concise rules into `.gastown/polecat-learnings.json` and `{townRoot}/orchestrator/learnings/<stack>.json`, bounded by ring-buffer eviction (8 entries per store, 800-byte prompt budget).

While Level 1 prevents repeating the same mistake within a few iterations, it has structural limits:
1. **Eviction loss:** High-signal lessons eventually age out or stay trapped in the learnings ring buffer instead of graduating into permanent coding standards (`internal/orchestrator/town/standards/*.md`) or state prompts (`internal/orchestrator/town/prompts/<flow>/*.md`).
2. **No cross-run failure aggregation:** Rework loops (`qa_review -> implementation`, `test_review -> implementation`, `design_review -> design`, `plan_review -> planning`), `no_progress_limit` pauses, and timeouts are logged to `.events.jsonl`, but nothing aggregates them to identify which prompts or standards are causing the most rework.
3. **Unvalidated prompt edits:** Editing prompts or standards by hand (or by an unguarded agent) risks prompt bloat and silent regressions on previously working states.

## Goal

Add **Level 2 recursive self-improvement** to Gas Town workflows: a closed-loop, eval-gated meta-workflow (`self-improve`) that:
1. **Mines** live workflow telemetry (`.events.jsonl` transitions) and Level 1 `polecat_learnings` stores to rank the highest-impact rework hotspots and graduation candidates.
2. **Proposes** minimal, budget-bounded patches to allowlisted prompt/standard/template-hint files.
3. **Evaluates** baseline vs. candidate prompts using a deterministic Go eval runner (`internal/llm` + `models.json`) against frozen regression fixtures, plus strict guardrails (immutable evaluator, allowlisted file paths, byte/line budgets, and `go test ./internal/orchestrator/...`).
4. **Promotes** passing proposals onto a git branch / PR with a structured before/after eval scorecard for human review, and records baseline rework metrics to verify live impact.

---

## Architecture

```
  .events.jsonl                 orchestrator/learnings/*.json
  (workflow transitions)        + rig/.gastown/polecat-learnings.json
         │                                     │
         └──────────────┬──────────────────────┘
                        ▼
        ┌───────────────────────────────┐
        │ 1. Harvester (Mine)           │  gt orchestrator evolve mine
        │ - Rework hotspot ranking      │
        │ - Learning graduation list    │
        └───────────────┬───────────────┘
                        ▼
        ┌───────────────────────────────┐
        │ 2. Propose Patch (LLM Agent)  │  self-improve.yaml: propose_patch
        │ - Edits allowlisted assets    │  (prompts/, standards/, YAML hints)
        │ - Enforces byte/line budgets  │
        └───────────────┬───────────────┘
                        ▼
        ┌───────────────────────────────┐
        │ 3. Immutable Eval Gate (Go)   │  gt orchestrator evolve eval
        │ - Diff allowlist & budget     │
        │ - Frozen fixture A/B replay   │
        │   (internal/llm + models.json)│
        │ - go test ./internal/orch...  │
        └───────────────┬───────────────┘
                        ▼
        ┌───────────────────────────────┐
        │ 4. Promote (Git Branch + PR)  │  self-improve.yaml: promote_patch
        │ - Branch + commit + scorecard │
        │ - Human review & merge        │
        └───────────────────────────────┘
```

---

## Component 1: Telemetry & Learning Harvester (`internal/orchestrator/evolution`)

### Inputs
1. **Event Feed (`{townRoot}/.events.jsonl`)**
   - Scans `workflow_start` and `workflow_transition` events within a configurable window (default: last 30 days / all available).
   - Counts total entries per `(template, state)`, failure/rework outcomes (`failure`, `rework`, `timeout`, `dependency_blocked`, `paused`), and computes rework rate `failures / total`.
   - Identifies the top rework edges (e.g., `qa_review -> implementation`, `test_review -> implementation`, `design_review -> design`).
2. **Learnings Stores**
   - Reads `{townRoot}/orchestrator/learnings/<stack>.json` and `{townRoot}/*/mayor/rig/.gastown/polecat-learnings.json`.
   - Aggregates normalized rules across rigs and flags entries with `hits >= MinGraduationHits` (default: `3`) as **graduation candidates** for `internal/orchestrator/town/standards/<stack>.md`.

### Output (`EvolutionReport`)
A deterministic JSON/Markdown report containing:
- `GeneratedAt`, `TownRoot`, `WindowDays`
- `ReworkHotspots`: ranked list of `(TemplateID, FromState, ToState, Outcome, Count, TotalStateRuns, ReworkRate)`
- `GraduationCandidates`: ranked list of `(Stack, Rule, TotalHits, Sources, TargetStandardFile)`
- `TopRecommendation`: highest-priority target (`"graduate_learning"` or `"reduce_rework_hotspot"`) with the exact target file path and supporting evidence.

---

## Component 2: Immutable Eval Gate (`internal/orchestrator/evolution`)

### Guardrail 1: Diff Allowlist & Immutable Evaluator
Before running any LLM calls, `ValidatePatchDiff` inspects `git diff --name-only` (or a candidate file list) against strict rules:
- **Allowed paths ONLY:**
  - `internal/orchestrator/town/prompts/<flow>/*.md` (excluding `self-improve/` prompts in Level 2)
  - `internal/orchestrator/town/standards/*.md`
  - `internal/orchestrator/town/STANDARDS.md`
  - `internal/orchestrator/town/SECURITY_STANDARDS.md`
- **Explicitly forbidden:**
  - Any eval fixtures (`internal/orchestrator/evolution/fixtures/...` or `gt-model-eval/...`)
  - Any Go source files (`*.go`) or test files (`*_test.go`)
  - Workflow FSM topology changes (deferred to Level 3)

### Guardrail 2: Byte & Line Budgets
To prevent prompt bloat:
- `internal/orchestrator/town/standards/<stack>.md` MUST remain `<= 900` bytes (`maxCodingStandardsContextBytes`), ensuring the entire standard fits without truncation.
- `internal/orchestrator/town/prompts/**/*.md` MUST not grow by more than `+15%` (or `+600` bytes, whichever is larger) in a single proposal; agents are instructed to tighten or prune redundant text when adding new guidance.

### Guardrail 3: Frozen Regression Fixtures (Go Runner via `internal/llm`)
Fixtures live as YAML files in `internal/orchestrator/evolution/fixtures/*.yaml` (and optional custom fixtures in `{townRoot}/orchestrator/eval-fixtures/*.yaml`).

Each fixture tests a specific prompt or coding standard against a realistic failure scenario:

```yaml
id: go-empty-slice-json
target_asset: internal/orchestrator/town/standards/go.md
role: polecat
description: Ensure Go JSON slice responses initialize non-nil empty slices
user_prompt: |
  Write a Go HTTP handler ListItems that returns JSON {"items": ...} when the store returns nil.
assertions:
  - type: regex
    pattern: '\[\][A-Za-z0-9_]+\{\}|make\(\[\]'
    description: Initializes non-nil slice
  - type: not_contains
    value: "var items []Item\n\tjson.NewEncoder"
    description: Does not encode a nil slice directly
```

Supported deterministic assertion types:
- `contains` / `not_contains` (case-sensitive or `ignore_case: true`)
- `regex` / `not_regex`
- `valid_json` (optionally with `json_field` / `json_equals` / `json_in` checks for structured verdicts like `qa_review` or `design_review`)
- `max_chars` (prevents verbose drift)

### Baseline vs. Candidate Comparison
For each fixture matching the modified asset (plus a configurable regression set):
1. Loads **baseline** asset (from `git show HEAD:<path>` or `--baseline-dir`) and **candidate** asset (from working tree).
2. Runs both against the role's configured model from `models.json` via `internal/llm.Client` (with `--repeat N`, default `1`, temperature `0` / deterministic settings).
3. Computes `BaselinePassRate`, `CandidatePassRate`, `Delta`, `Regressions`, and `Improvements`.
4. **Gate decision:**
   - **PASS** if `AllowlistOK && BudgetOK && Regressions == 0 && CandidatePassRate >= BaselinePassRate` (and if `--require-improvement` is set, `Improvements > 0` or `CandidatePassRate > BaselinePassRate`).
   - **FAIL** otherwise, with exact per-fixture diffs.

---

## Component 3: CLI Surface (`gt orchestrator evolve`)

| Command | Purpose |
|---------|---------|
| `gt orchestrator evolve mine` | Mines `.events.jsonl` + learnings stores and prints JSON/Markdown `EvolutionReport`. |
| `gt orchestrator evolve check-diff` | Runs deterministic guardrails only (allowlist + byte/line budgets) with zero LLM calls. |
| `gt orchestrator evolve eval` | Runs full baseline vs. candidate fixture evaluation using `internal/llm` + `models.json` and emits a Markdown/JSON scorecard. |

---

## Component 4: `self-improve.yaml` Meta-Workflow

Embedded in `internal/orchestrator/town/templates/self-improve.yaml` with prompts under `internal/orchestrator/town/prompts/self-improve/`:

1. **`mine_failures` (role: `analyst`)**
   - Runs `gt orchestrator evolve mine --format json`.
   - If no actionable hotspots or graduation candidates exist, exits with `no_work` -> `done`.
   - Otherwise writes `.gastown/evolution-target.json` and transitions to `propose_patch`.
2. **`propose_patch` (role: `architect`)**
   - Reads `.gastown/evolution-target.json` and the target prompt/standard file.
   - Creates a clean git branch (`evolve/<timestamp>-<slug>`) and makes a minimal, surgical edit (pruning redundant wording if near budget).
   - Runs `gt orchestrator evolve check-diff` before claiming completion.
3. **`evaluate_patch` (role: `qa`)**
   - Runs `gt orchestrator evolve check-diff`, `gt orchestrator evolve eval --output .gastown/evolution-scorecard.md`, and `go test ./internal/orchestrator/...`.
   - Transitions: `success` -> `promote_patch`, `failure` -> `propose_patch` (capped by `review_failure_limit: 2`).
4. **`promote_patch` (role: `mayor`)**
   - Commits the allowlisted change on the `evolve/...` branch with the before/after eval scorecard in the commit/PR body.
   - Opens a PR (or leaves a ready-to-review branch + bead when offline/no `gh` auth) for human approval. Never force-merges to `main`.

---

## Future Extensions (Levels 3–4)
- **Level 3:** Extend allowlist to `StateHooks` tuning (`retry_hint`, `failure_hint`, `max_cmd_turns`) and automatic model-routing weight updates based on `(state, model)` success rates.
- **Level 4:** Score promoted `evolve/*` PRs by comparing 14-day pre-merge vs. post-merge rework rates in `.events.jsonl`, and feed that scorecard back into `self-improve` prompts.
