package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchitectureHeredocPreservesDeliveryContract(t *testing.T) {
	doc := "# Architecture\n\n## Delivery phases\n\n```yaml\ndelivery_phases:\n  - id: core\n    required_files:\n      - app/main.go\n    qa_verify_command: go test ./...\n```\n\n## Requirements\n\n### core\nCMD: is documentation, not a tool call\n"
	response := "```bash\nCMD: cat > architecture.md <<'DOC'\n" + doc + "DOC\n```\n"
	cmds := parseOrchestratedCommands(preprocessOrchestratedResponse(response))
	if len(cmds) != 1 {
		t.Fatalf("expected one heredoc command, got %q", cmds)
	}
	dir := t.TempDir()
	cmd := exec.Command("bash", "-e", "-c", prepareOrchestratedScript(cmds[0]))
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("write architecture: %v: %s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "architecture.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != doc {
		t.Fatalf("architecture payload was changed:\n%s", got)
	}
}

func TestParseOrchestratedCommands_skipsStandaloneEndEditLine(t *testing.T) {
	t.Parallel()
	in := `CMD: export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd update te-93y --status=in_progress
---END EDIT---
CMD: cd linkshelf && go test -count=1 ./internal/api/...`
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 2 {
		t.Fatalf("cmds = %#v", cmds)
	}
	for _, c := range cmds {
		if strings.Contains(c, "END EDIT") {
			t.Fatalf("unexpected END EDIT in cmd: %q", c)
		}
	}
	if strings.Contains(cmds[0], "\n---END EDIT---") {
		t.Fatalf("glued END EDIT in first cmd: %q", cmds[0])
	}
}

func TestPreprocessOrchestratedResponse_gluedEndEditCMD(t *testing.T) {
	in := `EDIT: linkshelf/internal/store/store_test.go
<<<<<<< SEARCH
store, err := NewStore()
=======
store, err := New()
>>>>>>> REPLACE
---END EDIT---CMD: cd rig/mayor/rig && go test ./linkshelf/internal/store -count=1 -v`
	got := preprocessOrchestratedResponse(in)
	if !strings.Contains(got, "---END EDIT---\nCMD:") && !strings.Contains(got, ">>>>>>> REPLACE\nCMD:") {
		t.Fatalf("want split END EDIT from CMD, got %q", got)
	}
	cmds := parseOrchestratedCommands(in)
	if len(cmds) < 1 {
		t.Fatalf("cmds = %v", cmds)
	}
	if strings.Contains(cmds[0], "END EDIT") {
		t.Fatalf("first cmd should be shell only: %q", cmds[0])
	}
}

func TestSanitizeOrchestratedShellCommand_goTestEllipsisGluedProse(t *testing.T) {
	t.Parallel()
	in := "cd testgt3/mayor/rig/linkshelf && go test -count=1 ./internal/store/...We need to run command."
	fixed, changed := sanitizeOrchestratedShellCommand(in)
	if !changed {
		t.Fatal("expected change")
	}
	if strings.Contains(fixed, "...We") || strings.Contains(fixed, "need") {
		t.Fatalf("prose still glued: %q", fixed)
	}
	if fixed != "cd testgt3/mayor/rig/linkshelf && go test -count=1 ./internal/store/..." {
		t.Fatalf("got %q", fixed)
	}
}

func TestStripNativeToolBlocksForCmdParse(t *testing.T) {
	t.Parallel()
	in := "---END WRITE---\n" +
		"CMD: cd linkshelf && go test -count=1 ./internal/store/... -run 'TestInitSchema'\n" +
		`{"outcome":"success","summary":"Schema file and test implemented, verification passed"}` + "\n" +
		"WRITE: linkshelf/internal/store/schema_test.go\n" +
		"package store\n" +
		"CMD: ls linkshelf/internal/store/schema_test.go\n"
	out := stripNativeToolBlocksForCmdParse(in)
	if strings.Contains(out, "package store") || strings.Contains(out, "WRITE:") {
		t.Fatalf("WRITE body should be stripped: %q", out)
	}
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 2 {
		t.Fatalf("want 2 cmds, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "outcome") || strings.Contains(cmds[1], "WRITE") {
		t.Fatalf("cmds=%v", cmds)
	}
}

func TestStripGluedOutcomeJSONFromLine_leadingColon(t *testing.T) {
	t.Parallel()
	in := `cd testgt3/mayor/rig/linkshelf && go test -count=1 ./internal/store/... -run 'TestInitSchema'
:"success","summary":"Schema file and test implemented, verification passed"}`
	got := stripGluedOutcomeJSONFromLine(in)
	if strings.Contains(got, "success") || strings.Contains(got, "summary") {
		t.Fatalf("got %q", got)
	}
	if !strings.Contains(got, "go test") {
		t.Fatalf("verify cmd should remain: %q", got)
	}
}

func TestStripGluedOutcomeJSONFromLine_midLineAllPassed(t *testing.T) {
	t.Parallel()
	in := `echo 'verify ok (no automated tests for this phase)' :"all_passed","summary":"Bead t3-t9l is closed and integration verified"}`
	got := stripGluedOutcomeJSONFromLine(in)
	if strings.Contains(got, "all_passed") || strings.Contains(got, "summary") {
		t.Fatalf("glued outcome json should be stripped: %q", got)
	}
	if !strings.Contains(got, "echo 'verify ok") {
		t.Fatalf("verify cmd should remain: %q", got)
	}
}

func TestStripGluedOutcomeJSONFromLine_midLineFailure(t *testing.T) {
	t.Parallel()
	in := `bd verify web-shell :"failure","summary":"index.html references /web/style.css but server serves at /"}`
	got := stripGluedOutcomeJSONFromLine(in)
	if strings.Contains(got, "failure") || strings.Contains(got, "summary") {
		t.Fatalf("glued failure json should be stripped: %q", got)
	}
	if !strings.Contains(got, "bd verify web-shell") {
		t.Fatalf("verify cmd should remain: %q", got)
	}
}

func TestParseOrchestratedCommands_goTestGluedProseAndJSON(t *testing.T) {
	t.Parallel()
	in := "CMD: cd testgt3/mayor/rig/linkshelf && go test -count=1 ./internal/store/...We need to run command.CMD: export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd close te-thd{\"outcome\":\"success\"}"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) < 2 {
		t.Fatalf("want >=2 commands, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "We need") {
		t.Fatalf("cmd[0]: %q", cmds[0])
	}
	if strings.Contains(cmds[1], "{") || strings.Contains(cmds[1], "outcome") {
		t.Fatalf("cmd[1] should be bd close only: %q", cmds[1])
	}
}

func TestSanitizeBdListCommand_limitGluedWithProse(t *testing.T) {
	cmd := "export BEADS_DIR=x && cd testgt3/mayor/rig && bd list --limit=0We need to output result"
	fixed, changed := sanitizeBdListCommand(cmd)
	if !changed {
		t.Fatal("expected change")
	}
	if strings.Contains(fixed, "0We") {
		t.Fatalf("prose still glued to limit: %q", fixed)
	}
	if !strings.Contains(fixed, "--limit=0") {
		t.Fatalf("want --limit=0: %q", fixed)
	}
}

func TestSanitizeOrchestratedShellCommand_stripsLeadingMarkdownBold(t *testing.T) {
	t.Parallel()
	in := "** export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd list --status=closed"
	fixed, changed := sanitizeOrchestratedShellCommand(in)
	if !changed {
		t.Fatal("expected change")
	}
	if strings.HasPrefix(fixed, "**") {
		t.Fatalf("leading ** still present: %q", fixed)
	}
	if !strings.HasPrefix(fixed, "export BEADS_DIR") {
		t.Fatalf("want export command: %q", fixed)
	}
}

func TestNormalizeOrchestratedToolLabel_cmdBoldColon(t *testing.T) {
	t.Parallel()
	got := normalizeOrchestratedToolLabel("CMD:** export BEADS_DIR=x && bd list")
	if got != "CMD: export BEADS_DIR=x && bd list" {
		t.Fatalf("got %q", got)
	}
}

func TestSanitizeBdListCommand_stripsPastedOutput(t *testing.T) {
	cmd := "export BEADS_DIR=x && cd testgt3/mayor/rig && bd list --limit=0 --status=closed(no output) | grep -Fi 'Implement linkshelf/' || true"
	fixed, changed := sanitizeBdListCommand(cmd)
	if !changed {
		t.Fatal("expected change")
	}
	if strings.Contains(fixed, "(no output)") {
		t.Fatalf("output artifact still present: %q", fixed)
	}
	if !strings.Contains(fixed, "--status=closed") {
		t.Fatalf("want clean status flag: %q", fixed)
	}
}

func TestValidateBdCommandBeadID_rejectsNumericClose(t *testing.T) {
	err := validateBdCommandBeadID("bd close 12", "", "testgt3")
	if err == nil || !strings.Contains(err.Error(), "bare number") {
		t.Fatalf("err = %v", err)
	}
}

func TestIsBdInfrastructureFailure_detectsDoltMissing(t *testing.T) {
	out := `Error: failed to open database: database "testgt3" not found on Dolt server at 127.0.0.1:3307`
	if !isBdInfrastructureFailure(nil, out) {
		t.Fatal("expected dolt missing detection")
	}
}

func TestSanitizeNativeFileContent_stripsEOFAndFences(t *testing.T) {
	in := "```go\npackage store\n\nimport \"fmt\"\n```\nEOF\n"
	got := sanitizeNativeFileContent(in)
	if strings.Contains(got, "```") || strings.Contains(got, "EOF") {
		t.Fatalf("want clean Go only: %q", got)
	}
	if !strings.HasPrefix(got, "package store") {
		t.Fatalf("want package first: %q", got)
	}
}

func TestStripMarkdownCodeFencesFromSource_goWrite(t *testing.T) {
	in := "```go\npackage store\n\nimport \"fmt\"\n```\n"
	got := stripMarkdownCodeFencesFromSource(in)
	if strings.Contains(got, "```") {
		t.Fatalf("fences remain: %q", got)
	}
	if !strings.HasPrefix(got, "package store") {
		t.Fatalf("want package line first: %q", got)
	}
}

func TestStripMarkdownFencesInHeredocScripts_stripsEOFInBody(t *testing.T) {
	script := "cat > f.go <<'EOF'\npackage main\nEOF\nEOF\n"
	got := stripMarkdownFencesInHeredocScripts(script)
	const marker = "<<'EOF'\n"
	i := strings.Index(got, marker)
	if i < 0 {
		t.Fatalf("missing heredoc opener: %q", got)
	}
	rest := got[i+len(marker):]
	j := strings.Index(rest, "\nEOF\n")
	if j < 0 {
		t.Fatalf("missing heredoc close: %q", got)
	}
	body := rest[:j]
	if strings.TrimSpace(body) != "package main" {
		t.Fatalf("heredoc body should not contain stray EOF line: %q", body)
	}
}

func TestStripMarkdownFencesInHeredocScripts(t *testing.T) {
	script := "cat > f.go <<'EOF'\n```go\npackage main\n```\nEOF\n"
	got := stripMarkdownFencesInHeredocScripts(script)
	if strings.Contains(got, "```go") || strings.Contains(got, "\n```\nEOF") {
		t.Fatalf("fences in script: %q", got)
	}
	if !strings.Contains(got, "package main") {
		t.Fatalf("missing body: %q", got)
	}
}

func TestPreprocessOrchestratedResponse_gluedFenceWriteCMD(t *testing.T) {
	in := "WRITE: linkshelf/internal/store/schema.go\npackage store\n}\n```WRITE: linkshelf/internal/store/schema_test.go\npackage store\nCMD: go test ./...\n"
	got := preprocessOrchestratedResponse(in)
	if !strings.Contains(got, "\nWRITE:") {
		t.Fatalf("want newline before second WRITE:, got %q", got)
	}
	ops := parseOrchestratedNativeEdits(got)
	if len(ops) != 2 {
		t.Fatalf("ops=%+v", ops)
	}
	cmds := parseOrchestratedCommands(got)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "go test") {
		t.Fatalf("cmds=%v", cmds)
	}
}

func TestUnwrapMarkdownInlineToolLines_backtickBdUpdate(t *testing.T) {
	t.Parallel()
	in := "`bd update te-rnd --status=in_progress`\n"
	got := preprocessOrchestratedResponse(in)
	if !strings.Contains(got, "CMD: bd update te-rnd") {
		t.Fatalf("want CMD prefix, got %q", got)
	}
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "bd update te-rnd") {
		t.Fatalf("cmds = %v", cmds)
	}
}

func TestFormatMalformedNativeEditFeedback_prosePath(t *testing.T) {
	t.Parallel()
	in := "EDIT: command with `<<<<<<< SEARCH` / `=======` / `>>>>>>> REPLACE` blocks.\n"
	got := FormatMalformedNativeEditFeedback(in)
	if got == "" || !strings.Contains(got, "rejected prose path") {
		t.Fatalf("got %q", got)
	}
	ops := parseOrchestratedNativeEdits(in)
	if len(ops) != 0 {
		t.Fatalf("prose EDIT must not parse, ops=%+v", ops)
	}
}

func TestFormatMalformedNativeEditFeedback_replaceOnly(t *testing.T) {
	t.Parallel()
	in := "EDIT: linkshelf/internal/api/handlers_test.go\n>>>>>>> REPLACE\n"
	got := FormatMalformedNativeEditFeedback(in)
	if got == "" || !strings.Contains(got, "<<<<<<< SEARCH") {
		t.Fatalf("got %q", got)
	}
	if !strings.Contains(got, "handlers_test.go") {
		t.Fatalf("got %q", got)
	}
}

func TestParseOrchestratedCommands_polecatMalformedTurn(t *testing.T) {
	t.Parallel()
	in := "`bd update te-rnd --status=in_progress`\nEDIT: linkshelf/internal/api/handlers_test.go\n>>>>>>> REPLACE\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "bd update te-rnd") {
		t.Fatalf("want bd update as CMD, got %v", cmds)
	}
	ops := parseOrchestratedNativeEdits(in)
	if len(ops) != 0 {
		t.Fatalf("malformed EDIT must not parse, ops=%+v", ops)
	}
	if got := FormatMalformedNativeEditFeedback(in); got == "" {
		t.Fatal("expected malformed EDIT feedback")
	}
}

func TestUnwrapMarkdownFencedToolBlocks_pythonCMD(t *testing.T) {
	t.Parallel()
	in := "```python\nCMD: export BEADS_DIR=x && cd rig/mayor/rig && bd close te-rnd\n```\n"
	got := unwrapMarkdownFencedToolBlocks(in)
	if !strings.HasPrefix(strings.TrimSpace(got), "CMD:") {
		t.Fatalf("got %q", got)
	}
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "bd close te-rnd") {
		t.Fatalf("cmds = %v", cmds)
	}
}

func TestUnwrapMarkdownFencedToolBlocks_boldCmdBashFence(t *testing.T) {
	t.Parallel()
	in := "**CMD:**\n```bash\ncd testgt4/mayor/rig && bd list --status=open\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "bd list --status=open") {
		t.Fatalf("expected 1 command, got %v", cmds)
	}
}

func TestUnwrapMarkdownFencedToolBlocks_goEDIT(t *testing.T) {
	t.Parallel()
	in := "```go\nEDIT: linkshelf/internal/api/handlers_test.go\n<<<<<<< SEARCH\nx\n=======\ny\n>>>>>>> REPLACE\n```\n"
	ops := parseOrchestratedNativeEdits(in)
	if len(ops) != 1 || ops[0].kind != "edit" || ops[0].search != "x" {
		t.Fatalf("ops = %+v", ops)
	}
}

func TestParseOrchestratedNativeEdits_acceptsEndEditAlias(t *testing.T) {
	in := `EDIT: linkshelf/internal/store/store_test.go
<<<<<<< SEARCH
old
=======
new
---END EDIT---
`
	ops := parseOrchestratedNativeEdits(in)
	if len(ops) != 1 || ops[0].kind != "edit" || ops[0].search != "old" {
		t.Fatalf("ops = %+v", ops)
	}
}

func TestParseOrchestratedCommands_jsonCMDObject(t *testing.T) {
	t.Parallel()
	in := `{ "CMD": "export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd list --status=open" }`
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("cmds = %#v", cmds)
	}
	if !strings.Contains(cmds[0], "bd list --status=open") {
		t.Fatalf("unexpected cmd: %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_jsonLowercaseCmd(t *testing.T) {
	t.Parallel()
	in := `{"cmd":"cd testgt3/mayor/rig/linkshelf && go mod tidy"}`
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "go mod tidy") {
		t.Fatalf("cmds = %#v", cmds)
	}
}

func TestUnwrapJSONCommandArray_convertsKeystrokesToMarkers(t *testing.T) {
	t.Parallel()
	in := `{
  "state_analysis": "need to fix tests",
  "commands": [
    {
      "keystrokes": "export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd update te-toa --status=in_progress",
      "is_blocking": true,
      "timeout_sec": 10
    },
    {
      "keystrokes": "READ: linkshelf/internal/api/handlers_test.go",
      "is_blocking": true,
      "timeout_sec": 10
    }
  ],
  "is_task_complete": false
}`
	got := unwrapJSONCommandArray(in)
	if !strings.Contains(got, "CMD: export BEADS_DIR") {
		t.Fatalf("want CMD: prefix, got %q", got)
	}
	if !strings.Contains(got, "bd update te-toa --status=in_progress") {
		t.Fatalf("missing bd update: %q", got)
	}
	if !strings.Contains(got, "READ: linkshelf/internal/api/handlers_test.go") {
		t.Fatalf("missing READ: %q", got)
	}
}

func TestUnwrapJSONCommandArray_existingCMDKeystrokes(t *testing.T) {
	t.Parallel()
	in := `{"commands": [{"keystrokes": "CMD: export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd list --status=open"}]}`
	got := unwrapJSONCommandArray(in)
	if !strings.Contains(got, "CMD: export BEADS_DIR") {
		t.Fatalf("want CMD preserved: %q", got)
	}
	// Should not double-prefix
	if strings.Contains(got, "CMD: CMD:") {
		t.Fatalf("double CMD: prefix: %q", got)
	}
}

func TestUnwrapJSONCommandArray_emptyCommands(t *testing.T) {
	t.Parallel()
	in := `{"commands": []}`
	got := unwrapJSONCommandArray(in)
	if got != in {
		t.Fatalf("empty array should return unchanged: %q", got)
	}
}

func TestUnwrapJSONCommandArray_noCommandsKey(t *testing.T) {
	t.Parallel()
	in := `{"outcome":"success","summary":"done"}`
	got := unwrapJSONCommandArray(in)
	if got != in {
		t.Fatalf("no commands key should return unchanged: %q", got)
	}
}

func TestUnwrapCmdsJSONArray_convertsInlineCommandEnvelope(t *testing.T) {
	t.Parallel()
	in := `I need to inspect the rig documents first.
{
  "cmds": [
    "cat testgt4m/mayor/rig/SPEC.md",
    "cat testgt4m/mayor/rig/architecture.md"
  ],
  "max_commands": 8
}
Then I will decide.`
	got := unwrapCmdsJSONArray(in)
	if !strings.Contains(got, "CMD: cat testgt4m/mayor/rig/SPEC.md") {
		t.Fatalf("want CMD: for first cmds entry, got %q", got)
	}
	if !strings.Contains(got, "CMD: cat testgt4m/mayor/rig/architecture.md") {
		t.Fatalf("want CMD: for second cmds entry, got %q", got)
	}
	// Original prose preserved.
	if !strings.Contains(got, "Then I will decide.") {
		t.Fatalf("prose should be preserved: %q", got)
	}
}

func TestUnwrapCmdsJSONArray_noCmdsKeyUnchanged(t *testing.T) {
	t.Parallel()
	in := `{"outcome":"failure","summary":"no commands here"}`
	got := unwrapCmdsJSONArray(in)
	if got != in {
		t.Fatalf("no cmds key should return unchanged: %q", got)
	}
}

func TestUnwrapCmdsJSONArray_emptyArrayUnchanged(t *testing.T) {
	t.Parallel()
	in := `some text {"cmds": []} more text`
	got := unwrapCmdsJSONArray(in)
	if got != in {
		t.Fatalf("empty cmds array should return unchanged: %q", got)
	}
}

func TestUnwrapCmdsJSONArray_invalidJsonSkipped(t *testing.T) {
	t.Parallel()
	in := `some text {"cmds": not valid json} more text`
	got := unwrapCmdsJSONArray(in)
	if got != in {
		t.Fatalf("invalid json block should be skipped: %q", got)
	}
}

func TestPreprocessOrchestratedResponse_jsonCommandArray(t *testing.T) {
	t.Parallel()
	in := `{"commands": [{"keystrokes": "cd testgt3/mayor/rig/linkshelf && go test -count=1 ./internal/api/..."}]}`
	got := preprocessOrchestratedResponse(in)
	if !strings.Contains(got, "CMD: cd testgt3") {
		t.Fatalf("want CMD: prefix after preprocessing: %q", got)
	}
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "go test") {
		t.Fatalf("cmds = %v", cmds)
	}
}

func TestUnwrapJSONCommandArray_whitespaceOnlyKeystrokes(t *testing.T) {
	t.Parallel()
	in := `{"commands": [{"keystrokes": "   "}, {"keystrokes": "real command here"}]}`
	got := unwrapJSONCommandArray(in)
	if !strings.Contains(got, "CMD: real command here") {
		t.Fatalf("want CMD: real command: %q", got)
	}
	if strings.Count(got, "CMD:") != 1 {
		t.Fatalf("want exactly 1 CMD:, got %q", got)
	}
}

func TestUnwrapJSONCommandArray_cmdKey(t *testing.T) {
	t.Parallel()
	in := `{"outcome":"failure","summary":"need to read","commands":[{"cmd":"READ: linkshelf/internal/api/handlers_test.go"}]}`
	got := unwrapJSONCommandArray(in)
	if !strings.Contains(got, "READ: linkshelf/internal/api/handlers_test.go") {
		t.Fatalf("want READ: command extracted, got %q", got)
	}
}

func TestUnwrapJSONToolCallCommand(t *testing.T) {
	t.Parallel()
	in := `{"toolCall":"toolCall","tool":"CMD","arguments":{"command":"bd update pr-1mv --status=in_progress","description":"Set bead in progress"}}`
	got := unwrapJSONToolCallCommand(in)
	if !strings.Contains(got, "CMD: bd update pr-1mv") {
		t.Fatalf("want CMD extracted, got %q", got)
	}
	if strings.Contains(got, "toolCall") || strings.Contains(got, "description") {
		t.Fatalf("still contains JSON: %q", got)
	}
}

func TestUnwrapJSONToolCallCommand_notToolCall(t *testing.T) {
	t.Parallel()
	in := `{"notToolCall":true,"tool":"CMD","arguments":{"command":"echo hi"}}`
	got := unwrapJSONToolCallCommand(in)
	if got != in {
		t.Fatalf("should return unchanged, got %q", got)
	}
}

func TestUnwrapJSONToolCallCommand_unknownToolReturnsOriginal(t *testing.T) {
	t.Parallel()
	in := `{"toolCall":"toolCall","tool":"UNKNOWN","arguments":{"command":"echo hi"}}`
	got := unwrapJSONToolCallCommand(in)
	if got != in {
		t.Fatalf("unknown tool should return original, got %q", got)
	}
}

func TestUnwrapJSONToolCallCommand_readTool(t *testing.T) {
	t.Parallel()
	in := `{"toolCall":"toolCall","tool":"READ","arguments":{"path":"pingapp/test_main.py"}}`
	got := unwrapJSONToolCallCommand(in)
	if !strings.Contains(got, "READ: pingapp/test_main.py") {
		t.Fatalf("want READ extracted, got %q", got)
	}
}

func TestPreprocessOrchestratedResponse_toolCallCommand(t *testing.T) {
	t.Parallel()
	in := "```json\n{\"toolCall\":\"toolCall\",\"tool\":\"CMD\",\"arguments\":{\"command\":\"export BEADS_DIR=x && bd close pr-1mv\"}}\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || !strings.Contains(cmds[0], "bd close pr-1mv") {
		t.Fatalf("want 1 cmd with bd close, got %v", cmds)
	}
	if strings.Contains(cmds[0], "toolCall") || strings.Contains(cmds[0], "arguments") {
		t.Fatalf("cmd contains JSON artifact: %q", cmds[0])
	}
}

func TestUnwrapJSONCommandArray_cmdKeyWithExtraFields(t *testing.T) {
	t.Parallel()
	in := `{"outcome":"failure","summary":"...","commands":[{"cmd":"export BEADS_DIR=x && cd testgt3/mayor/rig && bd update te-h2i --status=in_progress"},{"cmd":"READ: linkshelf/internal/api/handlers_test.go"}]}`
	got := unwrapJSONCommandArray(in)
	if !strings.Contains(got, "CMD: export BEADS_DIR") {
		t.Fatalf("want CMD: prefix added: %q", got)
	}
	if !strings.Contains(got, "READ: linkshelf/internal/api/handlers_test.go") {
		t.Fatalf("want READ: preserved: %q", got)
	}
}

func TestPreprocessOrchestratedResponse_stripsMinimaxChannelMarkers(t *testing.T) {
	in := "CMD: ls -R sample/mayor/rig/app/internal sample/mayor/rig/app/web sample/mayor/rig/app/cmd]<]minimax[>[<tool_call>\n]<]minimax[>[\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "minimax") || strings.Contains(cmds[0], "<tool_call") {
		t.Fatalf("sentinel leaked into command: %q", cmds[0])
	}
	if !strings.Contains(cmds[0], "app/cmd") {
		t.Fatalf("command lost its path: %q", cmds[0])
	}
}

func TestUnwrapDSMLToolCalls_execCommand(t *testing.T) {
	in := "<｜DSML｜tool_calls>\n<｜DSML｜invoke name=\"exec_command\">\n<｜DSML｜parameter name=\"cmd\" string=\"true\">cd sample/mayor/rig && cat SPEC.md</｜DSML｜parameter>\n</｜DSML｜invoke>\n</｜DSML｜tool_calls>"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 || cmds[0] != "cd sample/mayor/rig && cat SPEC.md" {
		t.Fatalf("DSML exec_command not unwrapped: got %v", cmds)
	}
}

func TestStripChannelMarkers_replacesWithNewline(t *testing.T) {
	in := "CMD: bd list --limit=0<|message|>prose text"
	got := stripChannelMarkers(in)
	if !strings.Contains(got, "\n") {
		t.Fatalf("want newline inserted, got %q", got)
	}
	// CMD line must end at --limit=0, prose on its own line
	cmds := parseOrchestratedCommands(got)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "prose") {
		t.Fatalf("cmd contains prose: %q", cmds[0])
	}
	if !strings.Contains(cmds[0], "--limit=0") {
		t.Fatalf("cmd missing --limit=0: %q", cmds[0])
	}
}

func TestStripChannelMarkers_inlineCmdAfterProseSentence(t *testing.T) {
	// Realistic LLM output: prose sentence ending with "." followed by CMD:
	// normalizeGluedCMDMarkers splits on .CMD: → . is non-alphanumeric
	in := "CMD: bd list --all<|message|>We need output.CMD: bd close te-abc"
	got := stripChannelMarkers(in)
	if strings.Count(got, "CMD:") != 2 {
		t.Fatalf("want 2 CMD: markers, got %q", got)
	}
	cmds := parseOrchestratedCommands(got)
	if len(cmds) != 2 {
		t.Fatalf("want 2 cmds, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "bd list --all") {
		t.Fatalf("cmd[0] wrong: %q", cmds[0])
	}
	if !strings.Contains(cmds[1], "bd close te-abc") {
		t.Fatalf("cmd[1] wrong: %q", cmds[1])
	}
}

func TestStripChannelMarkers_proseAfterCommand(t *testing.T) {
	// Prose after a command on the same line should not be slurped
	in := "CMD: bd list --all<|message|>We need output."
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "We need") {
		t.Fatalf("cmd contains prose: %q", cmds[0])
	}
	if !strings.Contains(cmds[0], "bd list --all") {
		t.Fatalf("cmd wrong: %q", cmds[0])
	}
}

func TestStripChannelMarkers_roleAndChannelTags(t *testing.T) {
	in := "<|start|>assistant<|channel|>analysis<|message|>CMD: bd list --limit=0"
	got := stripChannelMarkers(in)
	// Each tag replaced with \n; CMD: should be on its own line
	if !strings.Contains(got, "\nCMD:") || !strings.Contains(got, "bd list --limit=0") {
		t.Fatalf("got %q", got)
	}
	cmds := parseOrchestratedCommands(got)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "assistant") || strings.Contains(cmds[0], "analysis") {
		t.Fatalf("cmd contains role/channel text: %q", cmds[0])
	}
}

func TestStripChannelMarkers_noMarkersPassthrough(t *testing.T) {
	in := "CMD: bd list --limit=0\nCMD: bd close te-abc"
	got := stripChannelMarkers(in)
	if got != in {
		t.Fatalf("expected passthrough, got %q", got)
	}
}

func TestStripChannelMarkers_emptyReplacementBug_regression(t *testing.T) {
	// Empty string replacement caused:
	//   --limit=0<|message|>CMD: → --limit=0CMD: (CMD: split fails)
	// Newline replacement fixes it:
	//   --limit=0\nCMD: (CMD: on own line, split works)
	in := "CMD: bd list --limit=0<|message|>CMD: bd close te-abc"
	got := parseOrchestratedCommands(in)
	if len(got) != 2 {
		t.Fatalf("want 2 cmds (empty-replacement regression), got %d: %v", len(got), got)
	}
	if !strings.Contains(got[0], "bd list --limit=0") {
		t.Fatalf("cmd[0] wrong: %q", got[0])
	}
	if !strings.Contains(got[1], "bd close te-abc") {
		t.Fatalf("cmd[1] wrong: %q", got[1])
	}
}

func TestStripChannelMarkers_spaceReplacementBug_regression(t *testing.T) {
	// Space replacement caused bd list positional arg error:
	//   --limit=0<|message|>assistant analysis We need output.
	//   → --limit=0  assistant analysis We need output.
	//   → "bd list does not accept positional arguments"
	// Newline: prose lands on ignored lines.
	in := "CMD: export BEADS_DIR=x && cd rig && bd list --status=closed --limit=0<|message|><|start|>assistant<|channel|>analysis<|message|>We need output; likely shows closed beads."
	got := parseOrchestratedCommands(in)
	if len(got) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(got), got)
	}
	if strings.Contains(got[0], "We need") || strings.Contains(got[0], "assistant") || strings.Contains(got[0], "analysis") {
		t.Fatalf("cmd contains prose leftover: %q", got[0])
	}
	if !strings.HasSuffix(strings.TrimSpace(got[0]), "--limit=0") {
		t.Fatalf("cmd should end with --limit=0, got %q", got[0])
	}
}

func TestStripChannelMarkers_fullTurnRegression(t *testing.T) {
	// Exact reproduction of the LLM turn 8 pattern: single line, no \n, markers
	// as separators between commands and prose. After stripping, all CMDs must
	// be clean and the JSON outcome must be stripped.
	in := "CMD: export BEADS_DIR=$GT_ROOT/testgt4/.beads && cd $GT_ROOT/testgt4/mayor/rig && bd list --status=closed --limit=0<|message|><|start|>assistant<|channel|>analysis<|message|>We need output; likely shows many closed beads including one for index.html. Once we have ID, we will reopen and create file.CMD: export BEADS_DIR=$GT_ROOT/testgt4/.beads && cd $GT_ROOT/testgt4/mayor/rig && bd list --status=closed --limit=0<|message|><|start|>assistant<|channel|>analysis<|message|>We still need output; maybe the system not returning. Could be path issue.CMD: export BEADS_DIR=$GT_ROOT/testgt4/.beads && cd testgt4/mayor/rig && bd list --status=closed --limit=0<|message|><|start|>assistant<|channel|>analysis<|message|>We need output.{\"outcome\":\"failure\",\"summary\":\"Unable to list closed beads\"}"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) < 3 {
		t.Fatalf("want >=3 cmds, got %d: %v", len(cmds), cmds)
	}
	for i, c := range cmds {
		if strings.Contains(c, "We need") || strings.Contains(c, "assistant") || strings.Contains(c, "analysis") || strings.Contains(c, "outcome") {
			t.Fatalf("cmd[%d] contains prose or JSON: %q", i, c)
		}
		if !strings.Contains(c, "bd list") {
			t.Fatalf("cmd[%d] missing bd list: %q", i, c)
		}
	}
}

func TestParseOrchestratedCommands_stripsAssistantToolCallBlocks(t *testing.T) {
	t.Parallel()
	in := `ASSISTANT (tool call) Write input={"file_path": "/foo/bar.py", "content": "package foo"}
CMD: export BEADS_DIR=x && bd close te-abc`
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "bd close te-abc") {
		t.Fatalf("cmd wrong: %q", cmds[0])
	}
	if strings.Contains(cmds[0], "ASSISTANT") || strings.Contains(cmds[0], "tool call") {
		t.Fatalf("cmd contains tool call block: %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_stripsAssistantToolResultBlocks(t *testing.T) {
	t.Parallel()
	in := `ASSISTANT (tool result)
Tool ran without output or errors
CMD: export BEADS_DIR=x && bd list --limit=0`
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "ASSISTANT") || strings.Contains(cmds[0], "Tool ran") {
		t.Fatalf("cmd contains tool result block: %q", cmds[0])
	}
}

func TestIsBeadCloseCommand_noFalsePositiveOnScopedBdList(t *testing.T) {
	// The old strings.Contains("bd") && strings.Contains(" close") matched
	// scoped bd list output containing '=== closed implement ==='.
	forbidden := []struct {
		name string
		line string
	}{
		{"scoped bd list echo prefix", "echo '=== closed implement ==='"},
		{"scoped bd list inline", "bd list --status=closed"},
		{"scoped bd list open", "bd list --status=open"},
	}
	for _, tc := range forbidden {
		t.Run(tc.name, func(t *testing.T) {
			if isBeadCloseCommand(tc.line) {
				t.Fatalf("isBeadCloseCommand(%q) = true, want false", tc.line)
			}
		})
	}
	allowed := []struct {
		name string
		line string
	}{
		{"bd close", "bd close te-abc"},
		{"bd close no id", "bd close"},
		{"bd close space id", "bd close te-def"},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			if !isBeadCloseCommand(tc.line) {
				t.Fatalf("isBeadCloseCommand(%q) = false, want true", tc.line)
			}
		})
	}
}

func TestUnwrapAngleBracketCMD_multilineBlock(t *testing.T) {
	t.Parallel()
	in := `<CMD>
cd finally/mayor/rig && bd list --status=closed --limit=0 --filter="title:^Implement finally/"
</CMD>

<CMD>
cd finally/mayor/rig && bd list --status=open --limit=0 --filter="title:^Implement finally/"
</CMD>

<CMD>cd finally/mayor/rig && cat SPEC.md</CMD>`
	got := unwrapAngleBracketCMD(in)
	if strings.Contains(got, "<CMD") || strings.Contains(got, "</CMD>") {
		t.Fatalf("should strip CMD tags, got:\n%s", got)
	}
	if !strings.Contains(got, "CMD: cd finally/mayor/rig && bd list --status=closed") {
		t.Fatalf("want first CMD extracted, got:\n%s", got)
	}
	if !strings.Contains(got, "CMD: cd finally/mayor/rig && bd list --status=open") {
		t.Fatalf("want second CMD extracted, got:\n%s", got)
	}
	if !strings.Contains(got, "CMD: cd finally/mayor/rig && cat SPEC.md") {
		t.Fatalf("want inline CMD extracted, got:\n%s", got)
	}
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 3 {
		t.Fatalf("want 3 cmds parsed, got %d: %v", len(cmds), cmds)
	}
}

func TestStripFunctionalCommandsTags(t *testing.T) {
	t.Parallel()

	// Standalone opening/closing tags on their own lines should be stripped
	in := `<functional_commands>
CMD: go test ./...
</functional_commands>`
	got := stripFunctionalCommandsTags(in)
	if strings.Contains(got, "<functional_commands>") || strings.Contains(got, "</functional_commands>") {
		t.Fatalf("should strip tags, got:\n%s", got)
	}
	if !strings.Contains(got, "CMD: go test ./...") {
		t.Fatalf("want CMD preserved, got:\n%s", got)
	}

	// Inline tags wrapped around a command should be stripped, command preserved
	in = `<functional_commands>CMD: curl -s http://localhost:8080/ </functional_commands>`
	got = stripFunctionalCommandsTags(in)
	if strings.Contains(got, "<functional_commands>") || strings.Contains(got, "</functional_commands>") {
		t.Fatalf("should strip inline tags, got:\n%s", got)
	}
	if !strings.Contains(got, "CMD: curl -s http://localhost:8080/") {
		t.Fatalf("want CMD preserved, got:\n%s", got)
	}

	// No tags — passthrough unchanged
	in = "CMD: go test ./...\n{\"outcome\":\"success\"}"
	got = stripFunctionalCommandsTags(in)
	if got != in {
		t.Fatalf("no-tags input should be unchanged, got:\n%s", got)
	}

	// Self-closing tag
	in = `<functional_commands />`
	got = stripFunctionalCommandsTags(in)
	if strings.TrimSpace(got) != "" {
		t.Fatalf("self-closing tag should be stripped entirely, got:\n%s", got)
	}

	// Invoke tool tag stripped
	in = "<invoke_tool>\nCMD: python3 -c \"import sys; print(1)\"\n</invoke_tool>"
	got = stripFunctionalCommandsTags(in)
	if strings.Contains(got, "<invoke_tool>") || strings.Contains(got, "</invoke_tool>") {
		t.Fatalf("invoke_tool tags should be stripped, got:\n%s", got)
	}
	if !strings.Contains(got, "CMD: python3 -c \"import sys; print(1)\"") {
		t.Fatalf("want CMD preserved, got:\n%s", got)
	}
}

func TestIsOrchestratedShellNoiseLine_endCmd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		line string
		want bool
	}{
		{"---END CMD---", true},
		{"---END WRITE---", true},
		{"---END EDIT---", true},
		{"---end cmd---", true},
		{" ---END CMD--- ", true},
		{"---END", true},
		{"CMD: chmod +x pingapp/test_integration.sh", false},
		{"chmod +x pingapp/test_integration.sh", false},
	}
	for _, tc := range cases {
		if got := isOrchestratedShellNoiseLine(tc.line); got != tc.want {
			t.Fatalf("isOrchestratedShellNoiseLine(%q)=%v want %v", tc.line, got, tc.want)
		}
	}
}

func TestScrubNativeEditLinesFromShellCommand_endCmd(t *testing.T) {
	t.Parallel()
	in := "chmod +x pingapp/test_integration.sh\n---END CMD---"
	fixed, changed := scrubNativeEditLinesFromShellCommand(in)
	if !changed {
		t.Fatal("expected change")
	}
	if strings.Contains(fixed, "END CMD") {
		t.Fatalf("END CMD not scrubbed: %q", fixed)
	}
	if strings.TrimSpace(fixed) != "chmod +x pingapp/test_integration.sh" {
		t.Fatalf("got %q", fixed)
	}
	// CMD glue variant with newline as model emits: "CMD: cd x && cmd\n---END CMD---"
	in2 := "cd ping_rig/mayor/rig && chmod +x pingapp/test_integration.sh\n---END CMD---"
	fixed2, _ := sanitizeOrchestratedShellCommand(in2)
	if strings.Contains(fixed2, "END") {
		t.Fatalf("sanitize should remove END CMD: %q", fixed2)
	}
	if !strings.Contains(fixed2, "chmod +x pingapp/test_integration.sh") {
		t.Fatalf("cmd body lost: %q", fixed2)
	}
}

func TestParseOrchestratedCommands_withEndCmdNoise(t *testing.T) {
	t.Parallel()
	in := "CMD: cd ping_rig/mayor/rig && chmod +x pingapp/test_integration.sh\n---END CMD---\nCMD: cd ping_rig/mayor/rig/pingapp && test -s test_integration.sh && echo VERIFY_OK\n---END CMD---"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 2 {
		t.Fatalf("want 2 cmds, got %d: %v", len(cmds), cmds)
	}
	for _, c := range cmds {
		if strings.Contains(c, "END") {
			t.Fatalf("cmd contains END noise: %q", c)
		}
	}
	if !strings.Contains(cmds[0], "chmod +x pingapp/test_integration.sh") {
		t.Fatalf("cmd[0] wrong: %q", cmds[0])
	}
	if !strings.Contains(cmds[1], "test -s test_integration.sh") {
		t.Fatalf("cmd[1] wrong: %q", cmds[1])
	}
}

func TestStripTrailingProse_thoughtMarkers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"wc -c pwtest/mayor/rig/architecture.mdthought", "wc -c pwtest/mayor/rig/architecture.md"},
		{"wc -c pwtest/mayor/rig/architecture.mdthought Size is 6216 bytes", "wc -c pwtest/mayor/rig/architecture.md"},
		{"python3 -c \"print('ok')\"thought", "python3 -c \"print('ok')\""},
		{"python3 -c 'print(\"ok\")'thought and more text", "python3 -c 'print(\"ok\")'"},
		{"wc -c architecture.md</thought>", "wc -c architecture.md"},
		{"cat pwtest/mayor/rig/SPEC.mdThe architecture...", "cat pwtest/mayor/rig/SPEC.md"},
	}
	for _, c := range cases {
		got := stripTrailingProse(c.in)
		if got != c.want {
			t.Errorf("stripTrailingProse(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestIsOrchestratedShellNoiseLine_thought(t *testing.T) {
	t.Parallel()
	for _, tok := range []string{"thought", "</thought>", "<thought>", "thinking", "</thinking>", "---END CMD---"} {
		if !isOrchestratedShellNoiseLine(tok) {
			t.Errorf("expected %q to be recognized as noise line", tok)
		}
	}
}

func TestStripHTMLTagsFromShellCommand(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"</code> cat finally/backend/tests/test_portfolio_api.py</summary>", "cat finally/backend/tests/test_portfolio_api.py"},
		{"<details><summary><code>CMD:</code> ls</summary></details>", "CMD: ls"},
		{"cat architecture.md", "cat architecture.md"},
	}
	for _, c := range cases {
		got := stripHTMLTagsFromShellCommand(c.in)
		if got != c.want {
			t.Errorf("stripHTMLTagsFromShellCommand(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseOrchestratedCommands_FunctionEqualsXML(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "tool_call_function_parameter_shell",
			in:   "<tool_call>\n<function=CMD>\n<parameter=shell>\ncd tasks/mayor/rig && bd list\n</parameter>\n</function>\n</tool_call>",
			want: "cd tasks/mayor/rig && bd list",
		},
		{
			name: "function_parameter_command",
			in:   "<function=CMD>\n<parameter=command>\ncd tasks/mayor/rig && bd list --status=closed --limit=0\n</parameter>\n</function>\n</tool_call>",
			want: "cd tasks/mayor/rig && bd list --status=closed --limit=0",
		},
		{
			name: "function_positional_parameter_pair",
			in:   "<function=CMD>\n<parameter>shell</parameter>\n<parameter>cd tasks/mayor/rig && go test ./...</parameter>\n</function>",
			want: "cd tasks/mayor/rig && go test ./...",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmds := parseOrchestratedCommands(tc.in)
			if len(cmds) != 1 || cmds[0] != tc.want {
				t.Fatalf("parseOrchestratedCommands() = %v, want [%q]", cmds, tc.want)
			}
		})
	}
}

func TestParseOrchestratedCommands_LeakedXMLToolTags(t *testing.T) {
	t.Parallel()

	t.Run("glued_tool_call_with_arg_value", func(t *testing.T) {
		in := "I'll start by running the required commands: bead list and the verify command.<tool_call>CMD: cd tasks/mayor/rig && bd list --status=closed --limit=0</arg_value></tool_call><tool_call>CMD: cd tasks/mayor/rig && cd taskboard && go test ./...</arg_value></tool_call>"
		cmds := parseOrchestratedCommands(in)
		want := []string{
			"cd tasks/mayor/rig && bd list --status=closed --limit=0",
			"cd tasks/mayor/rig && cd taskboard && go test ./...",
		}
		if len(cmds) != len(want) {
			t.Fatalf("parseOrchestratedCommands() = %q, want %q", cmds, want)
		}
		for i := range want {
			if cmds[i] != want[i] {
				t.Errorf("cmd[%d] = %q, want %q", i, cmds[i], want[i])
			}
		}
	})

	t.Run("trailing_parameter_and_function_close_tags", func(t *testing.T) {
		in := "CMD: cd tasks/mayor/rig/taskboard && go test ./... </parameter> </function>"
		cmds := parseOrchestratedCommands(in)
		if len(cmds) != 1 || cmds[0] != "cd tasks/mayor/rig/taskboard && go test ./..." {
			t.Fatalf("parseOrchestratedCommands() = %q", cmds)
		}
	})

	t.Run("end_response_function_tag_after_cmd", func(t *testing.T) {
		in := "CMD: cd tasks/mayor/rig && bd list --status=closed --flat --limit=0\n<function=END_RESPONSE>\n</function>"
		cmds := parseOrchestratedCommands(in)
		if len(cmds) != 1 || cmds[0] != "cd tasks/mayor/rig && bd list --status=closed --flat --limit=0" {
			t.Fatalf("parseOrchestratedCommands() = %q", cmds)
		}
	})

	t.Run("unclosed_end_response_function_tag", func(t *testing.T) {
		in := "CMD: cd tasks/mayor/rig && bd list --flat\n<function=END_RESPONSE>"
		cmds := parseOrchestratedCommands(in)
		if len(cmds) != 1 || cmds[0] != "cd tasks/mayor/rig && bd list --flat" {
			t.Fatalf("parseOrchestratedCommands() = %q", cmds)
		}
	})

	t.Run("function_cmd_with_parameter_cd", func(t *testing.T) {
		in := "<tool_call>\n<function=CMD>\n<parameter=cd>\ntasks/mayor/rig && go test ./...\n</parameter>\n</function>\n</tool_call>"
		cmds := parseOrchestratedCommands(in)
		if len(cmds) != 1 || cmds[0] != "cd tasks/mayor/rig && go test ./..." {
			t.Fatalf("parseOrchestratedCommands() = %q", cmds)
		}
	})
}

func TestPreprocessOrchestratedResponse_DoesNotSplitEnglishProseReRead(t *testing.T) {
	t.Parallel()
	in := `Actually, let me re-read: "Incremental fixes only". Also check thread: and rewrite: prose.`
	got := preprocessOrchestratedResponse(in)
	if strings.Contains(got, "\nread:") || strings.Contains(got, "\nREAD:") || strings.Contains(got, "\nwrite:") {
		t.Fatalf("normal English prose was split into fake native tool call:\n%s", got)
	}
	// Uppercase glued native tool marker still splits cleanly.
	glued := "done.READ: taskboard/internal/store/store.go"
	if out := preprocessOrchestratedResponse(glued); !strings.Contains(out, "done.\nREAD: taskboard/internal/store/store.go") {
		t.Fatalf("uppercase glued READ: should still split, got:\n%s", out)
	}
}

func TestSanitizeOrchestratedShellCommandStripsDSMLTrailer(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"cd tasks/mayor/rig && bd list --status=open</｜DSML｜ parameter>", "cd tasks/mayor/rig && bd list --status=open"},
		{"cd taskboard && go build ./...</｜｜DSML｜｜ parameter>", "cd taskboard && go build ./..."},
		{"cd tasks/mayor/rig && ls web/</｜｜DSML｜｜ parameter>", "cd tasks/mayor/rig && ls web/"},
		{"cd tasks/mayor/rig && git log --oneline -5</br>", "cd tasks/mayor/rig && git log --oneline -5"},
		{"cd tasks/mayor/rig && ls taskboard/<br/>", "cd tasks/mayor/rig && ls taskboard/"},
	} {
		got, changed := sanitizeOrchestratedShellCommand(tc.in)
		if !changed || got != tc.want {
			t.Fatalf("in=%q: got %q changed=%v, want %q", tc.in, got, changed, tc.want)
		}
	}
}

func TestParseLLMResponse_heredocTerminatorWithTrailingNoise(t *testing.T) {
	resp := "CMD: cd tasks/mayor/rig && cat > TEST_PLAN.md << 'EOF'\n# Test Plan\nline<br/>kept\nEOF</br>\n"
	cmds, _, hallucinated := parseLLMResponse(resp)
	if hallucinated {
		t.Fatal("unexpected hallucinated flag")
	}
	if len(cmds) != 1 {
		t.Fatalf("expected 1 command, got %d: %v", len(cmds), cmds)
	}
	if !strings.HasSuffix(cmds[0], "\nEOF") {
		t.Fatalf("expected clean EOF terminator, got %q", cmds[0])
	}
	if !strings.Contains(cmds[0], "line<br/>kept") {
		t.Fatalf("expected heredoc body to stay verbatim, got %q", cmds[0])
	}
}
