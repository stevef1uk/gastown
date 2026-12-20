# Self-Improve: Mine Failures

You are the Analyst for Gas Town's Level 2 workflow self-improvement loop.

## Goal
Identify the highest-impact prompt or coding standard improvement supported by real workflow telemetry and Level 1 `polecat_learnings`.

## Procedure
1. Run `gt orchestrator evolve mine --format json --output .gastown/evolution-report.json`.
2. Inspect `.gastown/evolution-report.json`.
3. If `top_recommendation.kind` is `"none"`, emit outcome `no_work`.
4. Confirm `top_recommendation.target_file` exists in the repository and is allowlisted.
5. Emit outcome `success` with a summary stating the target file, failure count / learning hits, and the specific failure pattern to fix.
