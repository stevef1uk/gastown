package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

func TestParseOrchestratedCommands_gluedQuoteCMD(t *testing.T) {
	in := "CMD: bash -lc 'cd mockrig/mayor/rig && bd list --status=open'CMD: bash -lc 'cd mockrig/mayor/rig && bd ready'"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 2 {
		t.Fatalf("want 2 commands, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "--status=open") || strings.Contains(cmds[0], "CMD:") {
		t.Fatalf("cmd[0] should end at open quote, got %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_gluedDoubleQuoteCMD(t *testing.T) {
	in := `CMD: export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd create "Implement linkshelf/go.mod" && bd create "Implement linkshelf/cmd/server/main.go"CMD: cd testgt3/mayor/rig/linkshelf && go mod tidy`
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 2 {
		t.Fatalf("want 2 commands, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "go mod tidy") || strings.Contains(cmds[0], "CMD:") {
		t.Fatalf("cmd[0] should be bd create only: %q", cmds[0])
	}
	if !strings.Contains(cmds[1], "go mod tidy") {
		t.Fatalf("cmd[1]: %q", cmds[1])
	}
}

func TestParseOrchestratedCommands_dropsStandaloneEOF(t *testing.T) {
	in := "CMD: cat > plan.md <<'EOF'\n# Plan\nline\nEOF\nCMD: EOF\nCMD: wc -c plan.md"
	cmds := parseOrchestratedCommands(in)
	for _, c := range cmds {
		if strings.TrimSpace(c) == "EOF" {
			t.Fatalf("standalone EOF should be dropped, got %v", cmds)
		}
	}
}

func TestResponseHasUnterminatedHeredoc(t *testing.T) {
	truncated := "CMD: cat > plan.md <<'EOF'\n# Plan\nline two\nno terminator"
	if !responseHasUnterminatedHeredoc(truncated) {
		t.Fatal("expected truncated heredoc")
	}
	complete := "CMD: cat > plan.md <<'EOF'\n# Plan\nline two\nEOF\n"
	if responseHasUnterminatedHeredoc(complete) {
		t.Fatal("expected complete heredoc")
	}
}

func TestExtractBeadCreateTitle_quotedTitleInBashLc(t *testing.T) {
	cmd := `bash -lc 'export BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd create --type task --title "Implement linkshelf/go.mod per architecture" --description="Implement linkshelf/go.mod: see architecture.md"'`
	got := extractBeadCreateTitle(cmd)
	want := "Implement linkshelf/go.mod per architecture"
	if got != want {
		t.Fatalf("title = %q, want %q", got, want)
	}
	v := orchestrator.WorkflowValidation{
		BeadTitleContains: "Implement linkshelf/",
		RequiredFiles:     []string{"linkshelf/go.mod"},
	}
	if err := orchestrator.ValidateImplementBeadCreateTitle(got, v); err != nil {
		t.Fatalf("ValidateImplementBeadCreateTitle: %v", err)
	}
}

func TestParseOrchestratedCommands_gluedPlannerLine(t *testing.T) {
	in := "CMD: ls -R mockrig/mayor/rig/CMD: cat mockrig/mayor/rig/SPEC.mdCMD: cat mockrig/mayor/rig/architecture.md{\"outcome\":\"failure\"}"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 3 {
		t.Fatalf("want 3 commands, got %d: %v", len(cmds), cmds)
	}
	if cmds[0] != "ls -R mockrig/mayor/rig" {
		t.Fatalf("cmd[0]: %q", cmds[0])
	}
	if cmds[1] != "cat mockrig/mayor/rig/SPEC.md" {
		t.Fatalf("cmd[1]: %q", cmds[1])
	}
	if strings.Contains(cmds[2], "outcome") {
		t.Fatalf("cmd[2] should not include JSON tail: %q", cmds[2])
	}
}

func TestStripOutcomeLinesForCmdParse(t *testing.T) {
	in := "CMD: echo hi\n{\"outcome\":\"success\"}\nOUTCOME: success\n"
	out := stripOutcomeLinesForCmdParse(in)
	if strings.Contains(out, "outcome") && strings.Contains(out, "{") {
		t.Fatalf("outcome/json should be stripped: %q", out)
	}
	if !strings.Contains(out, "CMD: echo hi") {
		t.Fatalf("CMD line should remain: %q", out)
	}
}

func TestStripOutcomeLines_multilineJSONAfterHeredoc(t *testing.T) {
	in := "CMD: cat > plan.md <<'EOF'\n# Plan\nEOF\n{\n  \"outcome\": \"success\",\n  \"summary\": \"architecture.md written\"\n}\n"
	out := stripOutcomeLinesForCmdParse(in)
	cmds := parseOrchestratedCommands(in)
	if strings.Contains(out, "\"outcome\"") {
		t.Fatalf("multiline outcome json should be stripped from filtered text: %q", out)
	}
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if strings.Contains(cmds[0], "outcome") {
		t.Fatalf("outcome json must not be in shell script: %q", cmds[0])
	}
}

func TestStripOutcomeLines_preservesGoBracesInsideHeredoc(t *testing.T) {
	t.Parallel()
	in := "CMD: cat > f.go <<'EOF'\npackage p\n\ntype T struct {\n\tx int\n}\n\nfunc F() {}\nEOF\n{\"outcome\":\"success\"}\n"
	out := stripOutcomeLinesForCmdParse(in)
	if !strings.Contains(out, "}\n\nfunc F") && !strings.Contains(out, "}\nfunc F") {
		t.Fatalf("heredoc closing braces stripped:\n%s", out)
	}
	if strings.Contains(out, `"outcome"`) {
		t.Fatalf("outcome json should be stripped after heredoc: %q", out)
	}
}

func TestIsOrchestratedOutcomeLine_goBraces(t *testing.T) {
	t.Parallel()
	if isOrchestratedOutcomeLine("}") || isOrchestratedOutcomeLine("{") {
		t.Fatal("bare braces are valid Go heredoc lines, not outcome JSON")
	}
	if !isOrchestratedOutcomeLine(`{"outcome":"success"}`) {
		t.Fatal("single-line outcome JSON should match")
	}
	if !isOrchestratedOutcomeLine(`  "outcome": "success",`) {
		t.Fatal("outcome field line should match")
	}
}

func TestParseOrchestratedNativeEdits_PreservesJSONWriteBody(t *testing.T) {
	t.Parallel()
	in := "WRITE: pingapp/package.json\n{\n  \"name\": \"pingapp-e2e\",\n  \"devDependencies\": {\n    \"@playwright/test\": \"^1.50.0\"\n  }\n}\n---END WRITE---\nCMD: bd close pw-xbv\n"
	ops := parseOrchestratedNativeEdits(in)
	if len(ops) != 1 {
		t.Fatalf("expected 1 op, got %d", len(ops))
	}
	if ops[0].kind != "write" || ops[0].path != "pingapp/package.json" {
		t.Fatalf("unexpected op: %+v", ops[0])
	}
	if !strings.Contains(ops[0].content, `"@playwright/test"`) {
		t.Fatalf("expected package.json body to be preserved, got %q", ops[0].content)
	}
	normalized, err := validateAndNormalizeNativeGoContent("pingapp/package.json", ops[0].content)
	if err != nil {
		t.Fatalf("expected valid JSON content, got err: %v", err)
	}
	if !strings.Contains(normalized, `"@playwright/test"`) {
		t.Fatalf("normalized content missing @playwright/test: %q", normalized)
	}
	if _, err := validateAndNormalizeNativeGoContent("pingapp/package.json", ""); err == nil {
		t.Fatal("expected empty JSON body to be rejected")
	}
	if _, err := validateAndNormalizeNativeGoContent("pingapp/package.json", "{broken"); err == nil {
		t.Fatal("expected invalid JSON body to be rejected")
	}
}

// writeMinimalDesignSPEC creates SPEC.md with no HTTP/store contract (passes design alignment checks).
func writeMinimalDesignSPEC(t *testing.T, rigDir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(rigDir, "SPEC.md"), []byte("# Test rig\n\nFixture SPEC without HTTP API or store symbols.\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestValidateOrchestratedArtifacts_design(t *testing.T) {
	dir := t.TempDir()
	rig := filepath.Join(dir, "myrig", "mayor", "rig")
	if err := os.MkdirAll(rig, 0755); err != nil {
		t.Fatal(err)
	}
	writeMinimalDesignSPEC(t, rig)
	path := filepath.Join(rig, "architecture.md")
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	task := &orchestrator.Task{Hooks: orchestrator.StateHooks{Artifacts: "design"}}
	runner := newStateRunner(task, dir, "myrig")
	runner.track.designArchWritten = true
	if err := runner.validateArtifacts("success"); err == nil {
		t.Fatal("expected size validation error")
	}
	if err := os.WriteFile(path, make([]byte, 200), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runner.validateArtifacts("success"); err != nil {
		t.Fatalf("aligned arch with SPEC should pass design validation: %v", err)
	}
}

// TestValidateDesignArtifacts_architectureMustMatchSPEC ensures design success is blocked when
// architecture.md drifts from SPEC (regression for planner loops on planning validation).
func TestValidateDesignArtifacts_architectureMustMatchSPEC(t *testing.T) {
	dir := t.TempDir()
	rig := "linkshelf"
	rigDir := filepath.Join(dir, rig, "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	spec := `# Link Shelf MVP
| GET | / | 200, serve web/index.html | — |
| GET | /static/{file} | 200, file under web/ | 404 |
| GET | /api/links | 200, JSON array | — |
| POST | /api/links | 201 | 400 |
| DELETE | /api/links/{id} | 204 | 404 |

## Store
` + "```go\nfunc InitSchema(db *sql.DB) error\nfunc List(ctx context.Context) ([]Link, error)\nfunc Create(ctx context.Context, title, url string) (Link, error)\nfunc Delete(ctx context.Context, id int64) error\n```" + `

module linkshelf
`
	// Architect-style drift: /web/*, Store struct, InitDB, GetLinks — must fail at design, not planning.
	misalignedArch := strings.Repeat("# Architecture\n", 1) + `
| GET | /web/* | static assets |
Handlers use GetLinks, DeleteLink, NewHandler(store.Store). InitDB(db). type Store struct { DB *sql.DB }
` + strings.Repeat("detail line about packages and acceptance.\n", 40)

	alignedArch := `# Architecture for linkshelf

## HTTP
| GET | / | serve web/index.html |
| GET | /static/{file} | file under web/ |
| GET | /api/links | JSON list |
| POST | /api/links | create link |
| DELETE | /api/links/{id} | delete link |

## Store
Package-level List, Create, Delete, InitSchema on var DB — no Store struct.
` + strings.Repeat("Per-file layout and acceptance mapping for required_files.\n", 35)

	if err := os.WriteFile(filepath.Join(rigDir, "SPEC.md"), []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:           "linkshelf",
		MinArchitectureBytes: 200,
		BeadTitleContains:    "Implement ",
	}

	writeArch := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}

	writeArch(misalignedArch)
	err := validateDesignArtifacts(dir, rig, true, time.Now(), v)
	if err == nil {
		t.Fatal("expected design validation error for misaligned architecture")
	}
	if !strings.Contains(err.Error(), "design success blocked") && !strings.Contains(err.Error(), "SPEC/architecture misaligned") {
		t.Fatalf("want design gate error, got: %v", err)
	}
	for _, frag := range []string{"/web", "GetLinks", "Store struct", "InitDB"} {
		if !strings.Contains(err.Error(), frag) {
			t.Errorf("error should mention %q: %v", frag, err)
		}
	}

	writeArch(alignedArch)
	if err := validateDesignArtifacts(dir, rig, true, time.Now(), v); err != nil {
		t.Fatalf("aligned architecture should pass design validation: %v", err)
	}
}

func TestValidateDesignArtifacts_StaleForbiddenFileDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	rig := "testrig"
	rigDir := filepath.Join(dir, rig, "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "SPEC.md"), []byte("spec\n"), 0644); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:           "backend",
		MinArchitectureBytes: 10,
		RequiredFiles:        []string{"backend/.env.example", "backend/app.py"},
	}.WithDefaults()

	// Stale forbidden file created before the attempt start must NOT block.
	stalePath := filepath.Join(rigDir, ".env.example")
	if err := os.WriteFile(stalePath, []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(stalePath, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), []byte(strings.Repeat("a", 20)), 0644); err != nil {
		t.Fatal(err)
	}
	if err := validateDesignArtifacts(dir, rig, true, time.Now(), v); err != nil {
		t.Fatalf("stale forbidden file should not block: %v", err)
	}

	// A forbidden file written AFTER the attempt start must block.
	started := time.Now()
	if err := os.WriteFile(filepath.Join(rigDir, "app.py"), []byte("print(1)"), 0644); err != nil {
		t.Fatal(err)
	}
	err := validateDesignArtifacts(dir, rig, true, started, v)
	if err == nil || !strings.Contains(err.Error(), "must not exist in mayor/rig/") {
		t.Fatalf("forbidden file written this run should block, got: %v", err)
	}
}

func TestParseOrchestratedJSON_usesLastOutcome(t *testing.T) {
	in := `Assessment
{"outcome":"failure","summary":"duplicate beads"}
After fixes
{"outcome":"success","summary":"beads ok"}`
	o, s, ok := parseOrchestratedJSON(in)
	if !ok || o != "success" || s != "beads ok" {
		t.Fatalf("got outcome=%q summary=%q ok=%v", o, s, ok)
	}
}

func TestParseOrchestratedJSON_preservesQAFindings(t *testing.T) {
	in := `{"outcome":"failure","summary":"two defects","findings":[{"summary":"bad route","repair_bead_ids":["xx-main"],"evidence":"route output"},{"summary":"bad status","repair_bead_ids":["xx-web"],"evidence":"status output"}]}`
	o, s, ok := parseOrchestratedJSON(in)
	if !ok || o != "failure" {
		t.Fatalf("got outcome=%q ok=%v", o, ok)
	}
	report, ok := orchestrator.ParseQAFailureReport(s)
	if !ok || len(report.Findings) != 2 {
		t.Fatalf("findings lost: report=%+v ok=%v", report, ok)
	}
	if got := strings.Join(orchestrator.QAFailureRepairBeadIDs(report), ","); got != "xx-main,xx-web" {
		t.Fatalf("repair IDs = %q", got)
	}
}

func TestUpdateOrchestratedRetryAfterComplete_clearsOnStateChange(t *testing.T) {
	state := AgentState{
		OrchestratedRetry: &OrchestratedRetry{WorkflowID: "wf-1", State: "plan_review", Summary: "old"},
	}
	task := &orchestrator.Task{WorkflowID: "wf-1", State: "plan_review"}
	updateOrchestratedRetryAfterComplete(&state, task, "failure", "dup beads", "", "planning")
	if state.OrchestratedRetry != nil {
		t.Fatalf("expected retry cleared on cross-step transition, got %+v", state.OrchestratedRetry)
	}
}

func TestValidatePlanReviewCommand_rejectsDelete(t *testing.T) {
	if err := validatePlanReviewCommand("bd delete te-ajz --force", "mockrig"); err == nil {
		t.Fatal("expected reject")
	}
}

func TestParseOrchestratedCommands_stripsTOOLCALLSAndFakeLs(t *testing.T) {
	in := "CMD: ls -la mockrig/mayor/rig/backend/\n```[TOOL_CALLS]```\ntotal 24\ndrwxr-xr-x 2 user user 4096 Jun 25 10:00 .\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "ls -la") {
		t.Fatalf("got %q", cmds[0])
	}
	if strings.Contains(cmds[0], "TOOL_CALLS") || strings.Contains(cmds[0], "total 24") {
		t.Fatalf("junk in cmd: %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_markdownFencedCMD(t *testing.T) {
	in := "prose\n```CMD:\ncd mockrig/mayor/rig && bd list --status=closed\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd from fenced CMD, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "bd list") {
		t.Fatalf("got %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_markdownFencedCMDNoColon(t *testing.T) {
	in := "```CMD\nexport BEADS_DIR=$GT_ROOT/testgt3/.beads && cd testgt3/mayor/rig && bd list --status=closed --limit=0\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "bd list --status=closed") {
		t.Fatalf("got %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_markdownFencedCmdInline(t *testing.T) {
	in := "```cmd cd mockrig/mayor/rig && bd list --status=closed\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd from inline lowercase ```cmd, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "bd list") {
		t.Fatalf("got %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_markdownFencedCmdInlineColon(t *testing.T) {
	in := "```cmd: cd mockrig/mayor/rig && bd list --status=closed\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd from inline ```cmd:, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "bd list") {
		t.Fatalf("got %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_markdownFencedCmdInlineWithHeredoc(t *testing.T) {
	in := "```cmd cd mockrig/mayor/rig && cat > test.txt <<'EOF'\nhello world\nEOF\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd from inline ```cmd with heredoc, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "cat > test.txt") {
		t.Fatalf("got %q", cmds[0])
	}
	if !strings.Contains(cmds[0], "hello world") {
		t.Fatalf("heredoc body lost:\n%s", cmds[0])
	}
}

func TestParseOrchestratedCommands_markdownFencedCmdInlineWithJSON(t *testing.T) {
	in := "```cmd cd mockrig/mayor/rig && npm install\n```\n```json\n{\"outcome\":\"success\",\"summary\":\"done\"}\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd from inline ```cmd with JSON in same message, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "npm install") {
		t.Fatalf("got %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_markdownFencedCmdLowercaseOwnLine(t *testing.T) {
	in := "```cmd\ncd mockrig/mayor/rig && bd list --status=closed\n```\n"
	cmds := parseOrchestratedCommands(in)
	if len(cmds) != 1 {
		t.Fatalf("want 1 cmd from lowercase ```cmd on its own line, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "bd list") {
		t.Fatalf("got %q", cmds[0])
	}
}

func TestParseOrchestratedCommands_heredocPreservesGoClosingBraces(t *testing.T) {
	t.Parallel()
	in := `CMD: cd mockrig/mayor/rig && cat > linkshelf/internal/store/store.go <<'EOF'
package store

type Store interface {
	Get() string
}

func New() Store { return nil }
EOF
CMD: cd mockrig/mayor/rig/linkshelf && go build ./internal/store/...
{"outcome":"success","summary":"done"}`
	cmds := parseOrchestratedCommands(in)
	if len(cmds) < 1 {
		t.Fatalf("want heredoc cmd, got %v", cmds)
	}
	if !strings.Contains(cmds[0], "}\n\nfunc New") && !strings.Contains(cmds[0], "}\nfunc New") {
		t.Fatalf("closing brace line stripped from heredoc:\n%s", cmds[0])
	}
}

func TestRunOrchestratedCommand_heredocWritesGoWithClosingBraces(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "mockrig", "mayor", "rig", "linkshelf", "internal", "store")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := "export GT_ROOT=" + dir + " && cd mockrig/mayor/rig && cat > linkshelf/internal/store/store.go <<'EOF'\n" +
		"package store\n\ntype S struct {\n\tx int\n}\n\nfunc NewS() *S { return &S{} }\nEOF"
	env := []string{"GT_ROOT=" + dir, "HOME=" + dir, "PATH=/usr/bin:/bin"}
	if _, err := runOrchestratedCommand(cmd, dir, "", env, 0); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(rigDir, "store.go"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, "}\n\nfunc NewS") && !strings.Contains(body, "}\nfunc NewS") {
		t.Fatalf("written file missing closing braces:\n%s", body)
	}
}

func TestValidateQACommand_rejectsWorkspace(t *testing.T) {
	v := orchestrator.DefaultWorkflowValidation()
	if err := validateQACommand("cat /workspace/mockrig/src/foo.py", "mockrig", "", v); err == nil {
		t.Fatal("expected reject")
	}
	if err := validateQACommand("cd mockrig/mayor/rig && python3 -m unittest backend.test_fizzbuzz", "mockrig", "", v); err != nil {
		t.Fatalf("unittest should be allowed: %v", err)
	}
	if err := validateQACommand("python3 -m unittest backend.test_fizzbuzz -v", "mockrig", "", v); err == nil {
		t.Fatal("unittest without cd should be rejected")
	}
	if err := validateQACommand("python3 -m unittest backend.test_fizzbuzz -v | grep ok", "mockrig", "", v); err == nil {
		t.Fatal("unittest piped to grep should be rejected")
	}
	if err := validateQACommand(`if [ "$API_RESPONSE" != "[]" ]; then echo fail; fi`, "mockrig", "", v); err == nil {
		t.Fatal("expected reject shell if-block in QA")
	}
	if err := validateQACommand(`bd update <identified-bead-id> --status=open`, "mockrig", "", v); err == nil {
		t.Fatal("expected reject placeholder bead ID in QA")
	}
}

func TestValidateQACommand_rejectsHallucinatedAbsPath(t *testing.T) {
	v := orchestrator.DefaultWorkflowValidation()
	town := t.TempDir()
	rig := "ping_rig"
	if err := validateQACommand("cat /home/lane/AIArchives/archives/neonstrike/app/public/vite.svg", rig, town, v); err == nil {
		t.Fatal("expected reject hallucinated absolute path outside project")
	}
	if err := validateQACommand("head /nonexistent/global/path/file.txt", rig, town, v); err == nil {
		t.Fatal("expected reject absolute path outside project")
	}
	if err := validateQACommand("cat $GT_ROOT/ping_rig/mayor/rig/SPEC.md", rig, town, v); err != nil {
		t.Fatalf("env-var path should be allowed: %v", err)
	}
	if err := validateQACommand("ls "+filepath.Join(town, "ping_rig", "mayor", "rig"), rig, town, v); err != nil {
		t.Fatalf("path under town root should be allowed: %v", err)
	}
	if err := validateQACommand("cat /tmp/gt-agent.log", rig, town, v); err != nil {
		t.Fatalf("/tmp path should be allowed: %v", err)
	}
	// bd list is not a read-file command, so validateQAReadPath doesn't apply
	// (other QA validators may still reject it based on rig context)
}

func TestValidateDesignCommand_forbidsImplementation(t *testing.T) {
	cases := []string{
		"git -C mockrig/mayor/rig commit -m x",
		"mkdir -p mockrig/mayor/rig/backend",
		"cat > mockrig/mayor/rig/backend/fizzbuzz.py <<'EOF'",
		"python3 mockrig/mayor/rig/backend/main.py",
	}
	for _, cmd := range cases {
		if err := validateDesignCommand(cmd, "mockrig"); err == nil {
			t.Fatalf("expected reject for %q", cmd)
		}
	}
	if err := validateDesignCommand("cat > mockrig/mayor/rig/architecture.md <<'EOF'", "mockrig"); err != nil {
		t.Fatalf("architecture heredoc should be allowed: %v", err)
	}
	if err := validateDesignCommand("head -n 60 mockrig/mayor/rig/SPEC.md", "mockrig"); err != nil {
		t.Fatalf("head SPEC should be allowed: %v", err)
	}
	heredoc := "cat > mockrig/mayor/rig/architecture.md <<'EOF'\n# Architecture\nDescribe backend/fizzbuzz.py here.\nEOF"
	if err := validateDesignCommand(heredoc, "mockrig"); err != nil {
		t.Fatalf("architecture heredoc may mention backend/: %v", err)
	}
	heredocWithProse := "cat > mockrig/mayor/rig/architecture.md <<'EOF'\n# Architecture\nRun python3 -m unittest backend.test_fizzbuzz.\nThe workflow uses gt bd for CI.\nEOF"
	if err := validateDesignCommand(heredocWithProse, "mockrig"); err != nil {
		t.Fatalf("architecture heredoc may mention python3/gt bd in prose: %v", err)
	}
}

func TestNormalizeGluedEOFCMD(t *testing.T) {
	in := "EOF'CMD: bash -lc 'echo hi'"
	out := normalizeGluedCMDMarkers(in)
	if !strings.Contains(out, "EOF\nCMD:") {
		t.Fatalf("want EOF newline CMD, got %q", out)
	}
}

func TestRewriteBackendPathAfterCD(t *testing.T) {
	cmd := `bash -lc 'cd mockrig/mayor/rig && cat > mockrig/mayor/rig/backend/fizzbuzz.py <<EOF'`
	_, ok := rewriteBackendPathAfterCD(cmd, "mockrig", "")
	if ok {
		t.Fatalf("rewriteBackendPathAfterCD is disabled; should return ok=false, got ok=%v", ok)
	}
}

func TestRewriteLayoutPathAfterCD_linkshelf(t *testing.T) {
	cmd := `cd mockrig/mayor/rig && cat > mockrig/mayor/rig/linkshelf/web/app.js <<'EOF'`
	_, ok := rewriteBackendPathAfterCD(cmd, "mockrig", "linkshelf")
	if ok {
		t.Fatalf("rewriteBackendPathAfterCD is disabled; should return ok=false, got ok=%v", ok)
	}
}

func TestRewriteHallucinatedAbsoluteTownRoot(t *testing.T) {
	town := t.TempDir()
	cmd := "cd /home/ubuntu/gt/testgt3/mayor/rig/linkshelf && go mod tidy"
	fixed, ok := rewriteOrchestratedRigPlaceholders(cmd, town, "testgt3")
	if !ok {
		t.Fatal("expected rewrite")
	}
	if strings.Contains(fixed, "/home/ubuntu/gt") {
		t.Fatalf("hallucinated path should be gone: %q", fixed)
	}
	if !strings.Contains(fixed, "testgt3/mayor/rig/linkshelf") {
		t.Fatalf("want relative rig path: %q", fixed)
	}
}

func TestRewriteHallucinatedHomeGT(t *testing.T) {
	town := t.TempDir()
	cmd := "cd ~/gt/testgt3/mayor/rig/linkshelf && go mod tidy"
	fixed, ok := rewriteOrchestratedRigPlaceholders(cmd, town, "testgt3")
	if !ok {
		t.Fatal("expected rewrite")
	}
	if strings.Contains(fixed, "~testgt3") || strings.Contains(fixed, "~/gt") {
		t.Fatalf("must not break ~/gt into ~rig: %q", fixed)
	}
	if !strings.Contains(fixed, "testgt3/mayor/rig/linkshelf") {
		t.Fatalf("want relative path: %q", fixed)
	}
}

func TestRewriteOrchestratedRigPlaceholders(t *testing.T) {
	cmd := `export BEADS_DIR=$GT_ROOT/RIG/.beads && cd RIG/mayor/rig && bd create --type task --title "x"`
	fixed, ok := rewriteOrchestratedRigPlaceholders(cmd, t.TempDir(), "mockrig")
	if !ok {
		t.Fatal("expected rewrite")
	}
	if strings.Contains(fixed, "RIG/") {
		t.Fatalf("RIG placeholder should be gone: %q", fixed)
	}
	if !strings.Contains(fixed, "mockrig/mayor/rig") || !strings.Contains(fixed, "mockrig/.beads") {
		t.Fatalf("unexpected: %q", fixed)
	}
}

func TestRewritePlanMDPathAfterCD(t *testing.T) {
	cmd := `bash -lc 'cd mockrig/mayor/rig && cat > mockrig/mayor/rig/plan.md <<'"'"'EOF'"'"'
# Plan
EOF
'`
	fixed, ok := rewritePlanMDPathAfterCD(cmd, "mockrig")
	if !ok {
		t.Fatal("expected rewrite")
	}
	if strings.Contains(fixed, "mockrig/mayor/rig/plan.md") {
		t.Fatalf("should rewrite to plan.md only: %q", fixed)
	}
	if !strings.Contains(fixed, "cat > plan.md") {
		t.Fatalf("missing cat > plan.md: %q", fixed)
	}
}

func TestValidatePlanningCommand_forbidsImplementation(t *testing.T) {
	cases := []string{
		"cat > backend/fizzbuzz.py <<'EOF'",
		"git commit -m x",
		"python3 backend/main.py",
		"cd linkshelf && go test ./...",
		"cd mockrig/mayor/rig/linkshelf && go run ./cmd/server",
		"curl -sf http://127.0.0.1:8080/api/links",
	}
	for _, cmd := range cases {
		if err := validatePlanningCommand(cmd, "mockrig"); err == nil {
			t.Fatalf("expected reject for %q", cmd)
		}
	}
	plan := "cat > mockrig/mayor/rig/plan.md <<'EOF'\n# Plan\nEOF"
	if err := validatePlanningCommand(plan, "mockrig"); err != nil {
		t.Fatalf("plan heredoc should be allowed for flat rigs: %v", err)
	}
	nestedV := orchestrator.WorkflowValidation{
		LayoutRoot:    "linkshelf",
		RequiredFiles: []string{"linkshelf/internal/api/handlers.go", "linkshelf/cmd/server/main.go"},
	}
	if err := validatePlanningCommandWithProfile(plan, "", "mockrig", nestedV); err != nil {
		t.Fatalf("Planner must be able to amend plan.md for nested layouts: %v", err)
	}
	if err := validatePlanningCommandWithProfile("gt rig sync-planning mockrig --force", "", "mockrig", nestedV); err == nil {
		t.Fatal("Planner must not force regeneration over authored acceptance criteria")
	}
	if err := validatePlanningCommandWithProfile("gt rig sync-planning mockrig", "", "mockrig", nestedV); err != nil {
		t.Fatalf("non-destructive bead repair should remain available: %v", err)
	}
	planBackend := "bash -lc 'cat > mockrig/mayor/rig/plan.md <<'EOF'\nBead 1: Implement backend/fizzbuzz.py\nEOF'"
	if err := validatePlanningCommand(planBackend, "mockrig"); err != nil {
		t.Fatalf("plan heredoc body may mention backend/: %v", err)
	}
	planGitProse := `export BEADS_DIR=$GT_ROOT/finally/.beads && cd finally/mayor/rig && cat > plan.md <<'EOF'
### fi-ye7: db/.gitkeep
- Acceptance: File exists; commits to repo; directory persists in Git history.
EOF`
	if err := validatePlanningCommand(planGitProse, "finally"); err != nil {
		t.Fatalf("plan heredoc must allow git prose (.gitkeep, commits): %v", err)
	}
	if err := validatePlanningCommand("gt bd add -t task -m hello", "mockrig"); err == nil {
		t.Fatal("gt bd add should be rejected")
	}
	if err := validatePlanningCommand(`bash -lc 'cd mockrig/mayor/rig && bd create --type task --title "Implement backend/fizzbuzz.py"'`, "mockrig"); err != nil {
		t.Fatalf("bd create with backend/ in title should be allowed: %v", err)
	}
	if err := validatePlanningCommand("head -n 40 mockrig/mayor/rig/architecture.md", "mockrig"); err != nil {
		t.Fatalf("head architecture should be allowed: %v", err)
	}
	if err := validatePlanningCommand("cat > mockrig/mayor/rig/backend/foo.py <<'EOF'", "mockrig"); err == nil {
		t.Fatal("writing backend file should be rejected")
	}
}

func TestValidatePlanningCommand_planMDWriteBodyMentionsVerify(t *testing.T) {
	// Planner writes plan.md via echo/printf redirects; body prose may legitimately
	// mention verify commands (pytest, curl). Those must NOT be rejected as runtime runs.
	allowed := []string{
		`cd mockrig/mayor/rig && echo -e "# Plan\n- Bead 1: Implement pingapp/main.py\n- Verify: run pytest test_main.py\n" >> plan.md`,
		`cd mockrig/mayor/rig && printf '%s\n' '# Plan' 'Verify via pytest' 'smoke: curl http://127.0.0.1:8000/' >> plan.md`,
		`cd mockrig/mayor/rig && echo "run python3 pingapp/main.py then curl the health endpoint" >> plan.md`,
	}
	for _, cmd := range allowed {
		if err := validatePlanningCommand(cmd, "mockrig"); err != nil {
			t.Fatalf("plan.md write body mentioning verify should be allowed: %q: %v", cmd, err)
		}
	}
	// Actual runs of pytest/curl/python3 must still be rejected.
	rejected := []string{
		"pytest pingapp/test_main.py",
		"curl -sf http://127.0.0.1:8000/api/ping",
		"python3 pingapp/main.py",
		"cd mockrig/mayor/rig && pip install pytest",
	}
	for _, cmd := range rejected {
		if err := validatePlanningCommand(cmd, "mockrig"); err == nil {
			t.Fatalf("expected reject for %q", cmd)
		}
	}
	// Quoted pytest payload writing to a NON-plan.md file must still be rejected.
	if err := validatePlanningCommand(`echo "pytest verifies tests" > notes.txt`, "mockrig"); err == nil {
		t.Fatal("writing non-plan.md file with redirect must be rejected")
	}
}

func TestValidatePlanningArtifacts(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "mockrig", "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Use a validation with required files so the test actually validates bead creation
	v := orchestrator.WorkflowValidation{
		BeadTitleContains:    "Implement ",
		RequiredFiles:        []string{"mock/main.go", "mock/other.go"},
		MinArchitectureBytes: 500,
		MinPlanBytes:         250,
	}
	if err := validatePlanningArtifacts(dir, "mockrig", false, false, false, v); err == nil {
		t.Fatal("expected error without plan and beads")
	}
	if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), make([]byte, 500), 0644); err != nil {
		t.Fatal(err)
	}
	if err := orchestrator.WriteAlignedPlanningDocsForTest(rigDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "plan.md"), make([]byte, 250), 0644); err != nil {
		t.Fatal(err)
	}
	if err := validatePlanningArtifacts(dir, "mockrig", false, false, false, v); err == nil {
		t.Fatal("expected error without bead create/repair")
	}
	if err := validatePlanningArtifacts(dir, "mockrig", true, true, false, v); err == nil {
		t.Fatal("expected error when commands failed")
	}
	listOpenImplementationBeadsHook = func(_, _ string) ([]orchestrator.PlanBead, error) {
		return []orchestrator.PlanBead{}, nil
	}
	orchestrator.SetListImplementBeadsByStatusHook(func(_, _, status string) ([]orchestrator.PlanBead, error) {
		// Return beads for open status only; in_progress returns empty to avoid duplicates
		if status != "open" {
			return []orchestrator.PlanBead{}, nil
		}
		return []orchestrator.PlanBead{
			{ID: "mo-1", Title: "Implement mock/main.go per architecture"},
			{ID: "mo-2", Title: "Implement mock/other.go per architecture"},
		}, nil
	})
	defer func() {
		listOpenImplementationBeadsHook = nil
		orchestrator.SetListImplementBeadsByStatusHook(nil)
	}()
	if err := validatePlanningArtifacts(dir, "mockrig", false, true, false, v); err != nil {
		t.Fatalf("plan + implement beads should pass: %v", err)
	}
}

func TestValidateRequiredFilesHaveBeads_closedGreenBeads(t *testing.T) {
	town := t.TempDir()
	rig := "mockrig"
	rigDir := rigMayorRigDir(town, rig)
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:        "app",
		BeadTitleContains: "Implement ",
		RequiredFiles:     []string{"app/store.py"},
	}
	prev := orchestrator.ListImplementBeadsByStatusHook
	orchestrator.ListImplementBeadsByStatusHook = func(townRoot, rig string, v orchestrator.WorkflowValidation, status string) ([]orchestrator.PlanBead, error) {
		if status == "closed" {
			return []orchestrator.PlanBead{{ID: "te-done", Title: "Implement app/store.py per architecture"}}, nil
		}
		return nil, nil
	}
	defer func() { orchestrator.ListImplementBeadsByStatusHook = prev }()

	// Closed bead but no artifact on disk -> missing -> error.
	if err := validateRequiredFilesHaveBeads(town, rig, v); err == nil || !strings.Contains(err.Error(), "missing beads") {
		t.Fatalf("expected missing-bead error without artifact, got %v", err)
	}

	// Closed bead with a green artifact -> coverage satisfied -> nil.
	if err := os.MkdirAll(filepath.Join(rigDir, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "app/store.py"), []byte("def store_get(key):\n    return _STORE.get(key)\n\ndef store_set(key, value):\n    _STORE[key] = value\n    return True\n\n_STORE = {}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := validateRequiredFilesHaveBeads(town, rig, v); err != nil {
		t.Fatalf("expected nil with closed green bead, got %v", err)
	}
}

func TestValidateImplementationCommand(t *testing.T) {
	bad := []string{
		"gt bd list -t implementation -s open",
		"gt bd claim impl-1",
		"gt bead close 101",
		"```bash\ncmd\n```",
		"<<EOF > foo",
	}
	for _, cmd := range bad {
		if err := validateImplementationCommand(cmd, "mockrig"); err == nil {
			t.Fatalf("expected reject: %q", cmd)
		}
	}
	ok := []string{
		`bash -lc 'cd mockrig/mayor/rig && bd list --status=open'`,
		`bash -lc 'cd mockrig/mayor/rig && bd update hq-abc --status=in_progress'`,
		`cat > mockrig/mayor/rig/backend/fizzbuzz.py <<'EOF'`,
		`bash -lc 'cd mockrig/mayor/rig && git add backend && git commit -m "Implement x"'`,
	}
	bad = append(bad, "git push origin main", "git add .", "git add -A", "git add typescript")
	ok = append(ok, `bash -lc 'cd mockrig/mayor/rig && git add -A linkshelf && git commit -m "Implement x"'`)
	for _, cmd := range ok {
		if err := validateImplementationCommand(cmd, "mockrig"); err != nil {
			t.Fatalf("expected allow %q: %v", cmd, err)
		}
	}
}

func TestValidateProjectSetupCommand_rejectsImplementationWrites(t *testing.T) {
	v := orchestrator.WorkflowValidation{LayoutRoot: "linkshelf", QAVerifyCommand: "go test ./..."}
	cmds := []string{
		"cd testgt3/mayor/rig && touch linkshelf/web/app.js",
		"cd testgt3/mayor/rig/linkshelf && cat > cmd/server/main.go <<'EOF'",
		"mkdir -p linkshelf/internal/api",
		"go get -u <specific-dependency-if-any>",
		"cd testgt3/mayor/rig/linkshelf && go build ./...",
		"cd testgt3/mayor/rig/linkshelf && go run ./cmd/server",
		`bd create "x"CMD: go mod tidy`,
	}
	for _, cmd := range cmds {
		if err := validateProjectSetupCommand(cmd, "testgt3", v); err == nil {
			t.Fatalf("expected reject: %q", cmd)
		}
	}
	ok := []string{
		"cd testgt3/mayor/rig/linkshelf && go mod init linkshelf",
		"cd testgt3/mayor/rig/linkshelf && go mod tidy",
		"mkdir -p linkshelf",
	}
	for _, cmd := range ok {
		if err := validateProjectSetupCommand(cmd, "testgt3", v); err != nil {
			t.Fatalf("expected allow %q: %v", cmd, err)
		}
	}
}

func TestValidateProjectSetupArtifacts_rejectsHadCmdFailureForCustomGo(t *testing.T) {
	v := orchestrator.WorkflowValidation{
		LayoutRoot:      "linkshelf",
		QAVerifyCommand: "cd linkshelf && go run ./cmd/server",
		TestRunner:      "custom",
	}
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "mockrig", "mayor", "rig", "linkshelf")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "go.mod"), []byte("module linkshelf\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := validateProjectSetupArtifacts(dir, "mockrig", true, false, v); err == nil {
		t.Fatal("expected failure when commands failed even with custom Go verify")
	}
}

// TestValidateProjectSetupCommand_dualStackNodePhase verifies that a dual-stack
// rig's frontend delivery phase is treated as Node.js, not Python.
func TestValidateProjectSetupCommand_dualStackNodePhase(t *testing.T) {
	v := orchestrator.WorkflowValidation{
		LayoutRoot:         ".",
		BeadTitleContains:  "Implement finally/",
		QAVerifyCommand:    "cd backend && pytest && cd ../frontend && npm test",
		TestRunner:         "pytest",
		ActivePhaseIDField: "frontend-ui",
		DeliveryPhases: []orchestrator.DeliveryPhase{
			{
				ID:              "backend-core-data",
				RequiredFiles:   []string{"backend/market_data/simulator.py"},
				QAVerifyCommand: "cd backend && pytest backend/market_data",
			},
			{
				ID:              "frontend-ui",
				RequiredFiles:   []string{"frontend/components/Watchlist.tsx"},
				QAVerifyCommand: "cd frontend && npm test",
			},
		},
	}

	allowed := []string{
		"cd finally/mayor/rig && cd frontend && npm install",
		"cd finally/mayor/rig/frontend && npm install",
		"cd frontend && npm install",
		"cd finally/mayor/rig && cd frontend && yarn install",
		"cd finally/mayor/rig && npm install",
		"npm install",
		"yarn install",
	}
	for _, cmd := range allowed {
		if err := validateProjectSetupCommand(cmd, "finally", v); err != nil {
			t.Errorf("expected allow %q: %v", cmd, err)
		}
	}
}

// TestValidateProjectSetupArtifacts_dualStackNodePhase verifies artifact validation
// for a Node.js delivery phase requires the Node setup verify, not Python venv.
func TestValidateProjectSetupArtifacts_dualStackNodePhase(t *testing.T) {
	v := orchestrator.WorkflowValidation{
		LayoutRoot:         ".",
		BeadTitleContains:  "Implement finally/",
		QAVerifyCommand:    "cd backend && pytest && cd ../frontend && npm test",
		TestRunner:         "pytest",
		ActivePhaseIDField: "frontend-ui",
		DeliveryPhases: []orchestrator.DeliveryPhase{
			{
				ID:              "backend-core-data",
				RequiredFiles:   []string{"backend/market_data/simulator.py"},
				QAVerifyCommand: "cd backend && pytest backend/market_data",
			},
			{
				ID:              "frontend-ui",
				RequiredFiles:   []string{"frontend/components/Watchlist.tsx"},
				QAVerifyCommand: "cd frontend && npm test",
			},
		},
	}

	err := validateProjectSetupArtifacts("/tmp", "finally", false, false, v)
	if err == nil {
		t.Fatal("expected failure without verifyOK")
	}
	want := "npm install"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error should mention Node verify %q, got: %v", want, err)
	}

	if err := validateProjectSetupArtifacts("/tmp", "finally", false, true, v); err != nil {
		t.Fatalf("expected success with verifyOK=true: %v", err)
	}
}

// TestValidateProjectSetupArtifacts_dualStackPythonPhase verifies Python phases
// still require Python setup verify.
func TestValidateProjectSetupArtifacts_dualStackPythonPhase(t *testing.T) {
	v := orchestrator.WorkflowValidation{
		LayoutRoot:         ".",
		BeadTitleContains:  "Implement finally/",
		QAVerifyCommand:    "cd backend && pytest && cd ../frontend && npm test",
		TestRunner:         "pytest",
		ActivePhaseIDField: "backend-core-data",
		DeliveryPhases: []orchestrator.DeliveryPhase{
			{
				ID:              "backend-core-data",
				RequiredFiles:   []string{"backend/market_data/simulator.py"},
				QAVerifyCommand: "cd backend && pytest backend/market_data",
			},
			{
				ID:              "frontend-ui",
				RequiredFiles:   []string{"frontend/components/Watchlist.tsx"},
				QAVerifyCommand: "cd frontend && npm test",
			},
		},
	}

	err := validateProjectSetupArtifacts("/tmp", "finally", false, false, v)
	if err == nil {
		t.Fatal("expected failure without verifyOK")
	}
	want := ".venv/bin/python3 -c 'import pytest'"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error should mention Python verify, got: %v", err)
	}
}

func TestIsNodeInstallCommand(t *testing.T) {
	cases := []struct {
		cmd    string
		mgr    string
		wantOK bool
	}{
		{"cd frontend && npm install", "npm", true},
		{"cd frontend && npm ci", "npm", true},
		{"npm install", "npm", true},
		{"cd frontend && yarn install", "yarn", true},
		{"pnpm install", "pnpm", true},
		{"cd frontend && npm test", "npm", false},
		{"cd frontend && yarn build", "yarn", false},
	}
	for _, tc := range cases {
		if got := isNodeInstallCommand(tc.cmd, tc.mgr); got != tc.wantOK {
			t.Errorf("isNodeInstallCommand(%q, %q) = %v, want %v", tc.cmd, tc.mgr, got, tc.wantOK)
		}
	}
}

func TestVerifyKindHandler_nodeSetup(t *testing.T) {
	v := orchestrator.WorkflowValidation{
		LayoutRoot:         ".",
		BeadTitleContains:  "Implement finally/",
		QAVerifyCommand:    "cd backend && pytest && cd ../frontend && npm test",
		TestRunner:         "pytest",
		ActivePhaseIDField: "frontend-ui",
		DeliveryPhases: []orchestrator.DeliveryPhase{
			{
				ID:              "frontend-ui",
				RequiredFiles:   []string{"frontend/components/Watchlist.tsx"},
				QAVerifyCommand: "cd frontend && npm test",
			},
		},
	}
	r := &stateRunner{townRoot: "/tmp", rig: "finally", v: v}
	fn, ok := verifyKindHandlers["node_setup"]
	if !ok {
		t.Fatal("node_setup verify kind not registered")
	}
	got := fn(r)
	want := "cd frontend && npm install --ignore-scripts --prefer-offline --no-audit --no-fund"
	if got != want {
		t.Fatalf("node_setup verify = %q, want %q", got, want)
	}
}

func TestOrchestratedArtifactAutoOutcome_planningRequiresBeads(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "mockrig", "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := orchestrator.WriteAlignedPlanningDocsForTest(rigDir); err != nil {
		t.Fatal(err)
	}
	// Write plan.md with bead ID matching the hook (mo-1)
	plan := "# Test plan\n## Bead map\n### mo-1: main.go\n- Scope: test\n- Priority: high\n- Estimate: 2 days\n- Dependencies: none\n- Tags: core, mock\n- Description: This test implements the main.go file with basic functionality\n- Acceptance criteria: main function runs without errors\n- Test plan includes validation of the implementation\n- Additional notes: none\n"
	if err := os.WriteFile(filepath.Join(rigDir, "plan.md"), []byte(plan), 0644); err != nil {
		t.Fatal(err)
	}
	// Write TEST_PLAN.md for planning gate validation
	testPlan := "# Test Plan\n\n### mo-1\n- Test file: main_test.go\n- Phase: core\n- Scenarios:\n  - Test main function\n- Assertions:\n  - Status 200\n"
	if err := os.WriteFile(filepath.Join(rigDir, "TEST_PLAN.md"), []byte(testPlan), 0644); err != nil {
		t.Fatal(err)
	}
	task := &orchestrator.Task{
		AllowedOutcomes: []string{"success", "failure"},
		Hooks:           orchestrator.StateHooks{Artifacts: "planning"},
	}
	runner := newStateRunner(task, dir, "mockrig")
	if _, _, ok := runner.tryAutoOutcome(); ok {
		t.Fatal("should not auto-complete without bd create success")
	}
	listOpenImplementationBeadsHook = func(_, _ string) ([]orchestrator.PlanBead, error) {
		return []orchestrator.PlanBead{{ID: "mo-1", Title: "Implement mock/main.go per architecture"}}, nil
	}
	orchestrator.SetListImplementBeadsByStatusHook(func(_, _, _ string) ([]orchestrator.PlanBead, error) {
		return []orchestrator.PlanBead{{ID: "mo-1", Title: "Implement mock/main.go per architecture"}}, nil
	})
	defer func() {
		listOpenImplementationBeadsHook = nil
		orchestrator.SetListImplementBeadsByStatusHook(nil)
	}()
	runner.track.beadCreateOK = true
	if _, _, ok := runner.tryAutoOutcome(); !ok {
		// Debug: print the error from validateArtifacts
		err := runner.validateArtifacts("success")
		t.Logf("validateArtifacts error: %v", err)
		t.Fatal("should auto-complete with plan + bead create ok")
	}
}

func TestValidateDesignArtifacts_allowsStaleBackendPy(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "myrig", "mayor", "rig")
	backend := filepath.Join(rigDir, "backend")
	if err := os.MkdirAll(backend, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backend, "fizzbuzz.py"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), make([]byte, 250), 0644); err != nil {
		t.Fatal(err)
	}
	writeMinimalDesignSPEC(t, rigDir)
	task := &orchestrator.Task{Hooks: orchestrator.StateHooks{Artifacts: "design"}}
	runner := newStateRunner(task, dir, "myrig")
	runner.track.designArchWritten = true
	if err := runner.validateArtifacts("success"); err != nil {
		t.Fatalf("stale backend/*.py must not block design: %v", err)
	}
}

func TestValidateDesignCommand_allowsArchitectureMDInPlaceEdit(t *testing.T) {
	cases := []struct {
		cmd       string
		allow     bool
		rejectMsg string
	}{
		{"cd fin/mayor/rig && sed -i 's/`//g' architecture.md && wc -c architecture.md", true, ""},
		{"cd fin/mayor/rig && sed -i 's/finally\\/backend\\/app\\/db/finally\\/backend\\/db/g' architecture.md", true, ""},
		{"cd fin/mayor/rig && sed -i 's/use docker-compose.yml after cd finally/use layout-root-relative commands/' architecture.md", true, ""},
		{"cd fin/mayor/rig && patch architecture.md /tmp/docker.patch", true, ""},
		{"cd fin/mayor/rig && patch -p0 architecture.md <<'EOF'\n+CMD [\"uvicorn\", \"app.main:app\", \"--host\", \"0.0.0.0\", \"--port\", \"8010\"]\nEOF", true, ""},
		{"cd fin/mayor/rig && sed -i 's/install uv/RUN pip install uv/' architecture.md", true, ""},
		{"cd fin/mayor/rig && pip install uv", false, "must not run code"},
		{"cat fin/mayor/rig/architecture.md", true, ""},
		{"cd fin/mayor/rig && python3 run.py", false, "must not run code"},
		{"cd fin/mayor/rig && npm install", false, "must not run code"},
		{"cd fin/mayor/rig && docker-compose up", false, "must not run code"},
	}
	for _, c := range cases {
		err := validateDesignCommand(c.cmd, "fin")
		if c.allow && err != nil {
			t.Errorf("expected %q allowed, got: %v", c.cmd, err)
		}
		if !c.allow && err == nil {
			t.Errorf("expected %q rejected, got nil", c.cmd)
		}
		if !c.allow && err != nil && c.rejectMsg != "" && !strings.Contains(err.Error(), c.rejectMsg) {
			t.Errorf("expected reject message containing %q, got: %v", c.rejectMsg, err)
		}
	}
}

func writeImplementationBackendFiles(t *testing.T, townRoot, rig string) {
	t.Helper()
	backend := filepath.Join(townRoot, rig, "mayor", "rig", "backend")
	if err := os.MkdirAll(backend, 0755); err != nil {
		t.Fatal(err)
	}
	body := []byte("def run():\n    return 1\n\nif __name__ == '__main__':\n    run()\n")
	for _, name := range []string{"fizzbuzz.py", "main.py", "test_fizzbuzz.py"} {
		if err := os.WriteFile(filepath.Join(backend, name), body, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestValidateImplementationArtifacts_openBeadsRemain(t *testing.T) {
	countOpenMatchingBeadsHook = func(_, _ string, _ orchestrator.WorkflowValidation) (int, error) { return 2, nil }
	defer func() { countOpenMatchingBeadsHook = nil }()
	v := orchestrator.DefaultWorkflowValidation()
	v.BeadTitleContains = "Implement backend/"
	err := validateImplementationArtifacts(t.TempDir(), "mockrig", false, true, true, v)
	if err == nil || !strings.Contains(err.Error(), "open implement bead") {
		t.Fatalf("want open-bead error, got %v", err)
	}
}

func TestValidateImplementationArtifacts(t *testing.T) {
	countOpenMatchingBeadsHook = func(_, _ string, _ orchestrator.WorkflowValidation) (int, error) { return 0, nil }
	defer func() { countOpenMatchingBeadsHook = nil }()

	dir := t.TempDir()
	v := orchestrator.DefaultWorkflowValidation()
	if err := validateImplementationArtifacts(dir, "mockrig", false, false, false, v); err == nil {
		t.Fatal("expected error without bd close")
	}
	if err := validateImplementationArtifacts(dir, "mockrig", true, true, false, v); err != nil {
		t.Fatalf("hadCmdFailure should not block when compile passes on disk: %v", err)
	}
	writeImplementationBackendFiles(t, dir, "mockrig")
	v.RequiredFiles = []string{"backend/fizzbuzz.py", "backend/main.py", "backend/test_fizzbuzz.py"}
	v.MinImplementationFileBytes = 1
	v.MinSubstantiveLines = 1
	if err := validateImplementationArtifacts(dir, "mockrig", false, true, false, v); err != nil {
		t.Fatalf("bd close ok with backend files should pass: %v", err)
	}
	if err := validateImplementationArtifacts(dir, "mockrig", false, false, false, v); err != nil {
		t.Fatalf("all closed on disk without bd close this session should pass: %v", err)
	}
	vGo := v
	vGo.QAVerifyCommand = "cd linkshelf && go test ./..."
	if err := validateImplementationArtifacts(dir, "mockrig", false, true, false, vGo); err == nil || !strings.Contains(err.Error(), "verification must pass") {
		t.Fatalf("go profile requires green session verify before success: %v", err)
	}
	countOpenMatchingBeadsHook = func(_, _ string, _ orchestrator.WorkflowValidation) (int, error) { return 1, nil }
	if err := validateImplementationArtifacts(dir, "mockrig", false, true, false, vGo); err == nil {
		t.Fatal("expected error when open implement beads remain without session verify")
	}
	countOpenMatchingBeadsHook = func(_, _ string, _ orchestrator.WorkflowValidation) (int, error) { return 0, nil }
}

func TestValidateImplementationBeadFileWrite_rejectsClosedPath(t *testing.T) {
	dir := t.TempDir()
	rig := "mockrig"
	rigDir := filepath.Join(dir, rig, "mayor", "rig")
	if err := os.MkdirAll(filepath.Join(rigDir, "linkshelf", "internal", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:        "linkshelf",
		BeadTitleContains: "Implement ",
		RequiredFiles: []string{
			"linkshelf/internal/api/handlers.go",
			"linkshelf/cmd/server/main.go",
		},
	}
	orchestrator.ListImplementBeadsByStatusHook = func(_, _ string, _ orchestrator.WorkflowValidation, status string) ([]orchestrator.PlanBead, error) {
		switch status {
		case "closed":
			return []orchestrator.PlanBead{{
				ID:    "te-h",
				Title: "Implement linkshelf/internal/api/handlers.go per architecture",
			}}, nil
		case "in_progress":
			return []orchestrator.PlanBead{{
				ID:    "te-main",
				Title: "Implement linkshelf/cmd/server/main.go per architecture",
			}}, nil
		default:
			return nil, nil
		}
	}
	t.Cleanup(func() { orchestrator.ListImplementBeadsByStatusHook = nil })
	cmd := `cd mockrig/mayor/rig && cat > linkshelf/internal/api/handlers.go <<'EOF'
package api
EOF`
	err := validateImplementationBeadFileWrite(cmd, dir, rig, "te-main", v, nil, "")
	if err == nil {
		t.Fatal("expected reject write to closed-only path while active bead is main")
	}
	if !strings.Contains(err.Error(), "closed") {
		t.Fatalf("want closed-path error, got %v", err)
	}
}

func TestValidateImplementationBeadFileWrite_rejectsFullHeredocAllowsSed(t *testing.T) {
	dir := t.TempDir()
	rig := "mockrig"
	layout := "linkshelf"
	path := filepath.Join(dir, rig, "mayor", "rig", layout, "internal", "store")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "package store\n\n" + strings.Repeat("type Link struct { ID int; URL string }\nfunc (s *Store) GetAll() ([]Link, error) { return nil, nil }\n", 80)
	if err := os.WriteFile(filepath.Join(path, "store.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.DefaultWorkflowValidation()
	v.LayoutRoot = layout
	v.RequiredFiles = []string{layout + "/internal/store/store.go"}
	v.BeadTitleContains = "Implement "
	orchestrator.ListImplementBeadsByStatusHook = func(_, _ string, _ orchestrator.WorkflowValidation, status string) ([]orchestrator.PlanBead, error) {
		if status == "in_progress" {
			return []orchestrator.PlanBead{{
				ID:    "te-store",
				Title: "Implement linkshelf/internal/store/store.go per architecture",
			}}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { orchestrator.ListImplementBeadsByStatusHook = nil })
	heredoc := `cd mockrig/mayor/rig && cat > linkshelf/internal/store/store.go <<'EOF'
package store
EOF`
	errHeredoc := validateImplementationBeadFileWrite(heredoc, dir, rig, "te-store", v, nil, "")
	if errHeredoc == nil {
		t.Fatal("expected reject full heredoc on existing file")
	}
	if !strings.Contains(errHeredoc.Error(), "sed") {
		t.Fatalf("err = %v", errHeredoc)
	}
	sedCmd := `cd mockrig/mayor/rig && sed -i 's/x/y/' linkshelf/internal/store/store.go`
	if err := validateImplementationBeadFileWrite(sedCmd, dir, rig, "te-store", v, nil, ""); err != nil {
		t.Fatalf("sed should be allowed: %v", err)
	}
	patchCmd := `cd mockrig/mayor/rig && patch -p0 linkshelf/internal/store/store.go < fix.patch`
	if err := validateImplementationBeadFileWrite(patchCmd, dir, rig, "te-store", v, nil, ""); err != nil {
		t.Fatalf("patch should be allowed: %v", err)
	}

	mainDir := filepath.Join(dir, rig, "mayor", "rig", layout, "cmd", "server")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mainBody := "package main\n\n" + strings.Repeat("func handleGetLinks() {}\n", 10)
	if err := os.WriteFile(filepath.Join(mainDir, "main.go"), []byte(mainBody), 0o644); err != nil {
		t.Fatal(err)
	}
	vMain := v
	vMain.RequiredFiles = append(vMain.RequiredFiles, layout+"/cmd/server/main.go")
	orchestrator.ListImplementBeadsByStatusHook = func(_, _ string, _ orchestrator.WorkflowValidation, status string) ([]orchestrator.PlanBead, error) {
		if status == "in_progress" {
			return []orchestrator.PlanBead{{
				ID:    "te-main",
				Title: "Implement linkshelf/cmd/server/main.go per architecture",
			}}, nil
		}
		return nil, nil
	}
	mainHeredoc := `cd mockrig/mayor/rig && cat > linkshelf/cmd/server/main.go <<'EOF'
package main
EOF`
	if err := validateImplementationBeadFileWrite(mainHeredoc, dir, rig, "te-main", vMain, nil, ""); err != nil {
		t.Fatalf("cmd/main heredoc should be allowed: %v", err)
	}
}

func TestValidateImplementationCommand_oneInProgressBead(t *testing.T) {
	dir := t.TempDir()
	cmd := `bd update tg-abc --status=in_progress`
	if err := validateImplementationCommand(`bd update <identified-bead-id> --status=open`, "mockrig"); err == nil {
		t.Fatal("expected reject placeholder bead ID")
	}
	if err := validateImplementationCommand(`bd update BEAD_ID --status=in_progress`, "mockrig"); err == nil {
		t.Fatal("expected reject BEAD_ID template")
	}
	if err := validateImplementationCommandWithState(cmd, dir, "mockrig", "tg-xyz", orchestrator.DefaultWorkflowValidation(), false, nil, ""); err == nil {
		t.Fatal("expected reject second in_progress bead")
	}
	if err := validateImplementationCommandWithState(cmd, dir, "mockrig", "tg-abc", orchestrator.DefaultWorkflowValidation(), false, nil, ""); err != nil {
		t.Fatalf("same bead should be allowed: %v", err)
	}
}

func TestValidatePythonImplementationCommand(t *testing.T) {
	dir := t.TempDir()
	v := orchestrator.WorkflowValidation{
		RequiredFiles:   []string{"backend/requirements.txt"},
		QAVerifyCommand: "cd backend && python3 -m pytest -q",
	}
	if err := validatePythonImplementationCommand("python3 -m pip install -r backend/requirements.txt", dir, "mockrig", "", v, true); err == nil {
		t.Fatal("expected pip install rejected in implementation")
	}
	if err := validatePythonImplementationCommand("bd close tg-1", dir, "mockrig", "tg-1", v, false); err == nil {
		t.Fatal("expected bd close without verify rejected")
	}
}

func TestValidatePythonImplementationCommand_allowsBdCloseAfterPriorVerifyAttempt(t *testing.T) {
	dir := t.TempDir()
	v := orchestrator.WorkflowValidation{
		LayoutRoot:      "backend",
		PythonVenvDir:   ".venv",
		RequiredFiles:   []string{"backend/routes/__init__.py"},
		QAVerifyCommand: "cd backend && python3 -m pytest -q",
	}
	cmd := `export BEADS_DIR=$GT_ROOT/fin/.beads && cd fin/mayor/rig && cd backend && python3 -m pytest -q && bd close tg-1`
	if err := validatePythonImplementationCommand(cmd, dir, "fin", "tg-1", v, false); err != nil {
		t.Fatalf("expected bd close allowed when prior verify attempt exists: %v", err)
	}
}

func TestPythonVerifyTargetMatchesActiveBead_allowsCorrelatedTestPath(t *testing.T) {
	v := orchestrator.WorkflowValidation{LayoutRoot: "backend"}
	if !pythonVerifyTargetMatchesActiveBead("backend/test_database.py", "backend/database.py", v) {
		t.Fatal("expected correlated test path to be accepted for source bead")
	}
}

func TestAllowBeadCloseWhenVerifyIsPointless_rejectsPythonSourceWithRequiredTest(t *testing.T) {
	dir := t.TempDir()
	mayor := filepath.Join(dir, "mockrig", "mayor", "rig")
	if err := os.MkdirAll(filepath.Join(mayor, "backend", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mayor, "backend", "app", "market_data.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:    "backend",
		RequiredFiles: []string{"backend/app/market_data.py", "backend/tests/test_market_data.py"},
	}
	err := allowBeadCloseWhenVerifyIsPointless(mayor, "backend/app/market_data.py", "tg-1", v)
	if err == nil || !strings.Contains(err.Error(), "requires green verify") {
		t.Fatalf("expected source bead close rejected when required test path exists, got %v", err)
	}
}

func TestPythonImplementationVerifyAcceptance(t *testing.T) {
	v := orchestrator.WorkflowValidation{
		LayoutRoot:      "tasklist",
		PythonVenvDir:   ".venv",
		RequiredFiles:   []string{"tasklist/requirements.txt"},
		QAVerifyCommand: "pytest -v",
	}
	impl := orchestrator.ImplementationVerifyCommandForBead(v, t.TempDir(), "tasklist/requirements.txt")
	cmd := "cd testgt5/mayor/rig && test -x .venv/bin/python3 && .venv/bin/python3 -c 'import pytest'"
	if !commandMatchesQAVerify(cmd, impl) && !pythonVerifyCommandMatches(cmd, impl, v) {
		t.Fatalf("import pytest should satisfy per-bead verify %q", impl)
	}
}

func TestValidateGoImplementationCommand(t *testing.T) {
	dir := t.TempDir()
	mayor := filepath.Join(dir, "mockrig", "mayor", "rig")
	if err := os.MkdirAll(filepath.Join(mayor, "linkshelf"), 0755); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:      "linkshelf",
		QAVerifyCommand: "cd linkshelf && go test ./...",
	}
	town := dir
	rig := "mockrig"
	if err := validateGoImplementationCommand(`cat > linkshelf/go.sum <<'EOF'`, town, rig, mayor, "", v, true); err == nil {
		t.Fatal("expected reject go.sum heredoc")
	}
	if err := validateGoImplementationCommand("cd linkshelf && rm -f go.mod go.sum", town, rig, mayor, "", v, true); err == nil {
		t.Fatal("expected reject rm go.mod")
	}
	if err := validateGoImplementationCommand("bd close tg-1", town, rig, mayor, "", v, false); err == nil {
		t.Fatal("expected reject bd close without verify")
	}
	if err := validateGoImplementationCommand("bd close tg-1", town, rig, mayor, "", v, true); err != nil {
		t.Fatalf("bd close with verify ok should pass: %v", err)
	}
	if err := validateGoImplementationCommand("cd linkshelf && go run ./cmd/server", town, rig, mayor, "", v, true); err == nil {
		t.Fatal("expected reject go run before main.go exists")
	}
}

// TestValidateGoImplementationCommand_allowsPhaseVerifySmokeWithEmptyQueue is a
// regression test for the post-close loop: after the last implement bead closes,
// there is no active/next bead, but the harness still needs to run the active
// phase's profile-derived runtime smoke. That is the configured verify, so the
// compile-verify-only guard must allow it instead of rejecting it with a hint
// that points back to the same command.
func TestValidateGoImplementationCommand_allowsPhaseVerifySmokeWithEmptyQueue(t *testing.T) {
	dir := t.TempDir()
	mayor := filepath.Join(dir, "mockrig", "mayor", "rig")
	serverDir := filepath.Join(mayor, "pingapp", "cmd", "server")
	if err := os.MkdirAll(serverDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "main.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:    "pingapp",
		RequiredFiles: []string{"pingapp/cmd/server/main.go"},
		QAVerifyCommand: "set -eu; test -s pingapp/cmd/server/main.go; go test ./...; " +
			`go run ./cmd/server & SERVER_PID=$!; trap "kill $SERVER_PID 2>/dev/null || true" EXIT; ` +
			`sleep 2; curl -fsS http://localhost:8080/ping`,
	}
	smoke := "set -euo pipefail; cd 'mockrig/mayor/rig/pingapp' && rm -f .gt-smoke.pid && " +
		"(go run ./cmd/server/main.go >/dev/null 2>&1 & echo $! >.gt-smoke.pid) && " +
		"(echo GT_SMOKE:wait_root >&2) && (echo GT_SMOKE:GET:/ping >&2) && " +
		"curl -s --max-time 2 http://127.0.0.1:8080/ping >/dev/null && " +
		"(_gtsrv=$(cat .gt-smoke.pid 2>/dev/null); kill ${_gtsrv} 2>/dev/null || true; rm -f .gt-smoke.pid)"
	if err := validateGoImplementationCommand(smoke, dir, "mockrig", mayor, "", v, true); err != nil {
		t.Fatalf("phase verify smoke should be allowed with an empty bead queue: %v", err)
	}
	// The un-rewritten phase verify (with the harness's mayor/rig cd prefix) is
	// equally sanctioned.
	phaseWithCD := "cd 'mockrig/mayor/rig' && " + v.QAVerifyCommand
	if err := validateGoImplementationCommand(phaseWithCD, dir, "mockrig", mayor, "", v, true); err != nil {
		t.Fatalf("configured phase verify should be allowed with an empty bead queue: %v", err)
	}
	// A raw server start with no phase-verify shape is still not a valid verify command.
	raw := "cd mockrig/mayor/rig/pingapp && go run ./cmd/server"
	if err := validateGoImplementationCommand(raw, dir, "mockrig", mayor, "", v, true); err == nil {
		t.Fatal("expected reject raw go run that is not the configured phase verify")
	}
}

// TestValidateGoImplementationCommand_wrappedHostRunE2E is a regression test for the
// integration-test phase: the harness wraps the compose E2E verify into a
// server-bootstrap script (go run + curl + docker compose), and the
// compile-verify-only guard must not reject that wrapped command as a premature
// manual server run on a non-server bead.
func TestValidateGoImplementationCommand_wrappedHostRunE2E(t *testing.T) {
	dir := t.TempDir()
	mayor := filepath.Join(dir, "mockrig", "mayor", "rig")
	if err := os.MkdirAll(filepath.Join(mayor, "linkshelf", "cmd", "server"), 0755); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot: "linkshelf",
		RequiredFiles: []string{
			"linkshelf/go.mod",
			"linkshelf/cmd/server/main.go",
		},
		QAVerifyCommand: "cd linkshelf && go test ./...",
	}
	town := dir
	rig := "mockrig"
	wrapped := `set -euo pipefail; rm -f .gt-e2e.pid .gt-e2e.log && (go run ./cmd/server >.gt-e2e.log 2>&1 & echo $! >.gt-e2e.pid) && _gtok=0; for _i in 1 2 3 4; do curl -s --connect-timeout 1 --max-time 2 http://127.0.0.1:8080/ >/dev/null && _gtok=1 && break; sleep 1; done && test "$_gtok" = 1 && docker compose -f docker-compose.yml down 2>/dev/null; docker compose -f docker-compose.yml up --exit-code-from playwright && rc=$? && (_gtsrv=$(cat .gt-e2e.pid 2>/dev/null); kill "$_gtsrv" 2>/dev/null || true; rm -f .gt-e2e.pid .gt-e2e.log) && exit $rc`
	// The wrapped E2E is the harness's own verify for this phase; it must pass even
	// though it contains go run + curl on a non-server (integration-test) bead.
	if err := validateGoImplementationCommand(wrapped, town, rig, mayor, "", v, true); err != nil {
		t.Fatalf("wrapped host-run E2E should be allowed: %v", err)
	}
	// A manual go run on the same non-server bead must still be rejected.
	if err := validateGoImplementationCommand("cd linkshelf && go run ./cmd/server", town, rig, mayor, "", v, true); err == nil {
		t.Fatal("expected reject manual go run on non-server bead")
	}
}

func TestValidateGoImplementationCommand_flatLayoutBlocksCmdTree(t *testing.T) {
	dir := t.TempDir()
	mayor := filepath.Join(dir, "mockrig", "mayor", "rig")
	if err := os.MkdirAll(filepath.Join(mayor, "pingapp"), 0755); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot: "pingapp",
		RequiredFiles: []string{
			"pingapp/main.go",
			"pingapp/main_test.go",
		},
		QAVerifyCommand: "cd pingapp && go test ./...",
	}
	town := dir
	rig := "mockrig"
	if err := validateGoImplementationCommand("cd pingapp && rm -rf cmd && mkdir -p cmd && go build ./cmd/...", town, rig, mayor, "", v, true); err == nil {
		t.Fatal("expected reject rm -rf cmd on flat layout")
	}
	if err := validateGoImplementationCommand("cd pingapp && go build ./cmd/...", town, rig, mayor, "", v, true); err == nil {
		t.Fatal("expected reject go build ./cmd on flat layout")
	}
	if err := validateImplementationCommand("cd mockrig/mayor/rig/pingapp && rm -rf cmd", rig); err == nil {
		t.Fatal("expected reject rm -rf under mayor/rig")
	}
}

func TestOrchestratedArtifactAutoOutcome_design(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "myrig", "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), make([]byte, 250), 0644); err != nil {
		t.Fatal(err)
	}
	writeMinimalDesignSPEC(t, rigDir)
	task := &orchestrator.Task{
		AllowedOutcomes: []string{"success", "failure"},
		Hooks:           orchestrator.StateHooks{Artifacts: "design"},
	}
	runner := newStateRunner(task, dir, "myrig")
	if _, _, ok := runner.tryAutoOutcome(); ok {
		t.Fatal("stale architecture.md must not auto-complete design without write this run")
	}
	runner.track.designArchWritten = true
	o, _, ok := runner.tryAutoOutcome()
	if !ok || o != "success" {
		t.Fatalf("want auto success after write this run, got ok=%v outcome=%q", ok, o)
	}
}

func TestOrchestratedCommandEnv_pinsRigBeadsForPlanning(t *testing.T) {
	town := t.TempDir()
	townBeads := filepath.Join(town, ".beads")
	rigBeads := filepath.Join(town, "mockrig", ".beads")
	for _, d := range []string{townBeads, rigBeads} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	base := []string{"BEADS_DIR=" + townBeads, "GT_ROOT=" + town}
	planTask := &orchestrator.Task{
		Validation: orchestrator.DefaultWorkflowValidation(),
		Hooks:      orchestrator.StateHooks{Env: orchestrator.StateEnvHooks{BeadsDir: true}},
	}
	env := newStateRunner(planTask, town, "mockrig").commandEnv(base)
	if got := envLookup(env, "BEADS_DIR"); got != rigBeads {
		t.Fatalf("planning BEADS_DIR = %q, want %q", got, rigBeads)
	}
	designTask := &orchestrator.Task{Validation: orchestrator.DefaultWorkflowValidation()}
	env = newStateRunner(designTask, town, "mockrig").commandEnv(base)
	if got := envLookup(env, "BEADS_DIR"); got != townBeads {
		t.Fatalf("design should not override BEADS_DIR: got %q", got)
	}
}

func TestOrchestratedCommandEnv_createsPythonVenv(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	host, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	// Test environment creation with the interpreter just checked, rather
	// than an unrelated user pyenv shim outside the test fixture.
	t.Setenv("GT_PYTHON3", host)
	town := t.TempDir()
	rigDir := filepath.Join(town, "mockrig", "mayor", "rig")
	layoutDir := filepath.Join(rigDir, "tasklist")
	if err := os.MkdirAll(layoutDir, 0755); err != nil {
		t.Fatal(err)
	}
	v := orchestrator.WorkflowValidation{
		LayoutRoot:    "tasklist",
		RequiredFiles: []string{"tasklist/requirements.txt"},
	}
	task := &orchestrator.Task{
		Validation: v,
		Hooks: orchestrator.StateHooks{
			Env: orchestrator.StateEnvHooks{BeadsDir: true, PythonVenv: "create"},
		},
	}
	env := newStateRunner(task, town, "mockrig").commandEnv(os.Environ())
	virt := envLookup(env, "VIRTUAL_ENV")
	if virt == "" {
		t.Fatal("missing VIRTUAL_ENV")
	}
	wantVenv := filepath.Join(rigDir, ".venv")
	virtAbs, err := filepath.Abs(virt)
	if err != nil {
		t.Fatal(err)
	}
	wantAbs, err := filepath.Abs(wantVenv)
	if err != nil {
		t.Fatal(err)
	}
	if virtAbs != wantAbs {
		t.Fatalf("VIRTUAL_ENV=%q want mayor/rig/.venv at %q (not under layout)", virt, wantAbs)
	}
	if strings.Contains(virt, filepath.Join("tasklist", ".venv")) {
		t.Fatalf("venv must not be under layout_root: %q", virt)
	}
	if _, err := os.Stat(filepath.Join(wantVenv, "bin", "python3")); err != nil {
		t.Fatalf("venv python missing under mayor/rig: %v", err)
	}
	py := envLookup(env, "GT_PYTHON3")
	if py == "" || !strings.Contains(py, filepath.Join("mayor", "rig", ".venv")) {
		t.Fatalf("GT_PYTHON3=%q", py)
	}
}

func TestValidateQACommand_rejectsLayoutWrites(t *testing.T) {
	t.Parallel()
	v := linkshelfWebProfile()
	cases := []string{
		`cd mockrig/mayor/rig && sed -i 's|/static/app.js|/app.js|g' linkshelf/web/index.html`,
		`cd mockrig/mayor/rig && cat > linkshelf/web/index.html <<'EOF'\n<html></html>\nEOF`,
		`cd mockrig/mayor/rig/linkshelf && tee web/index.html <<'EOF'\n<html></html>\nEOF`,
	}
	for _, cmd := range cases {
		if err := validateQACommand(cmd, "mockrig", "", v); err == nil {
			t.Fatalf("expected reject for %q", cmd)
		} else if !strings.Contains(err.Error(), "must not modify") {
			t.Fatalf("unexpected error for %q: %v", cmd, err)
		}
	}
	if err := validateQACommand(`cd mockrig/mayor/rig && head -n 5 linkshelf/web/index.html`, "mockrig", "", v); err != nil {
		t.Fatalf("read-only head should pass: %v", err)
	}
}

func TestValidateQAArtifacts_failureAllowsFailedSmoke(t *testing.T) {
	v := orchestrator.DefaultWorkflowValidation()
	v.BeadTitleContains = "Implement "
	err := validateQAArtifacts(t.TempDir(), "r", "failure", true, true, false, false, false, v)
	if err != nil {
		t.Fatalf("failure outcome should pass with bd list only (failed smoke is the finding): %v", err)
	}
	err = validateQAArtifacts(t.TempDir(), "r", "all_passed", true, true, false, false, false, v)
	if err == nil || !strings.Contains(err.Error(), "failed commands") {
		t.Fatalf("all_passed should reject hadCmdFailure, got %v", err)
	}
}

// TestValidateProjectSetupCommand_nodeJSBypassesPlaceholderCheck verifies
// that Node.js project_setup commands are NOT rejected for containing
// markdown placeholder-like patterns like ** or <>, since config files
// (next.config.js, tsconfig.json etc.) legitimately contain those.
func TestValidateProjectSetupCommand_nodeJSBypassesPlaceholderCheck(t *testing.T) {
	nodeJS := orchestrator.WorkflowValidation{
		QAVerifyCommand: "cd frontend && npm test",
		RequiredFiles:   []string{"frontend/next.config.js"},
	}

	cases := []struct {
		name string
		cmd  string
	}{
		{
			name: "heredoc with JSDoc ** pattern",
			cmd: `cat > frontend/next.config.js << 'EOF'
/** @type {import('next').NextConfig} */
const nextConfig = { output: 'export' };
module.exports = nextConfig;
EOF`,
		},
		{
			name: "heredoc with JSX <> pattern",
			cmd: `cat > frontend/src/app/page.tsx << 'EOF'
const Page = () => <div>Hello</div>;
export default Page;
EOF`,
		},
		{
			name: "npm install with ** in path",
			cmd:  "cd frontend && npm install some-package@**",
		},
		{
			name: "echo with ** in comment",
			cmd:  `echo "/* ** this is a comment ** */" > frontend/test.txt`,
		},
		{
			name: "npm install with <> in URL",
			cmd:  "cd frontend && npm install https://npm.pkg.github.com/<org>/<package>",
		},
		{
			name: "plain cd and ls (no placeholders)",
			cmd:  "cd frontend && ls -la",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProjectSetupCommand(tc.cmd, "finally", nodeJS)
			if err != nil {
				t.Errorf("Node.js command should be allowed, got: %v", err)
			}
		})
	}
}

// TestValidateProjectSetupCommand_nonNodeRejectsPlaceholders verifies
// that non-Node.js commands with placeholder patterns are still rejected.
func TestValidateProjectSetupCommand_nonNodeRejectsPlaceholders(t *testing.T) {
	nonNode := orchestrator.WorkflowValidation{
		QAVerifyCommand: "pytest",
		RequiredFiles:   []string{"backend/main.py"},
		TestRunner:      "pytest",
	}

	cases := []struct {
		name string
		cmd  string
	}{
		{
			name: "python with ** pattern",
			cmd:  `echo "** bold **" > backend/README.md`,
		},
		{
			name: "go with ** pattern",
			cmd:  `echo "/* ** comment ** */" > main.go`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProjectSetupCommand(tc.cmd, "finally", nonNode)
			if err == nil {
				t.Error("non-Node command with ** should be rejected, got nil")
			}
		})
	}
}

func envLookup(env []string, key string) string {
	prefix := key + "="
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return e[len(prefix):]
		}
	}
	return ""
}

func TestCommandRemovesRigRoot(t *testing.T) {
	reject := []string{
		"rm -rf pwtest",
		"rm -rf pwtest/",
		"rm -r pwtest",
		"rm -rf ./pwtest",
		"rm -rf ~/gt/pwtest",
		"rm -rf /home/stevef/gt/pwtest",
		"cd /home/stevef/gt && rm -rf pwtest",
		"rm -rf $GT_ROOT/pwtest",
		"rm -rf ${GT_ROOT}/pwtest/",
		"rm -rf /tmp/x && rm -rf pwtest && echo done",
	}
	for _, cmd := range reject {
		if !commandRemovesRigRoot(cmd, "pwtest") {
			t.Errorf("expected reject %q", cmd)
		}
	}
	allow := []string{
		"rm -rf pwtest/mayor/rig/codeindex.json",
		"rm -rf cmd",
		"cd pingapp && rm -rf cmd && mkdir -p cmd",
		"rm -rf pwtest/mayor/rig/node_modules",
		"rm -rf otherrig",
		"cat pwtest/SPEC.md",
		"go build ./...",
	}
	for _, cmd := range allow {
		if commandRemovesRigRoot(cmd, "pwtest") {
			t.Errorf("expected allow %q", cmd)
		}
	}
}

func TestCommandRemovesRigFromRegistry(t *testing.T) {
	reject := []string{
		"gt rig remove pwtest",
		"gt rig delete pwtest",
		"gt rig rm pwtest",
		"gt rig remove pwtest --force",
		"cd /home/stevef/gt && gt rig remove pwtest",
	}
	for _, cmd := range reject {
		if !commandRemovesRigFromRegistry(cmd, "pwtest") {
			t.Errorf("expected reject %q", cmd)
		}
	}
	allow := []string{
		"gt rig list",
		"gt rig remove otherrig",
		"gt rig set-phase pwtest core",
		"gt rig sync-planning pwtest --force",
		"gt rig add pwtest https://example.com/repo.git --prefix pw",
	}
	for _, cmd := range allow {
		if commandRemovesRigFromRegistry(cmd, "pwtest") {
			t.Errorf("expected allow %q", cmd)
		}
	}
}

func TestDesignTrackHandler_setsDesignArchWrittenOnHeredoc(t *testing.T) {
	heredoc := "cat > myrig/mayor/rig/architecture.md <<'EOF'\n# Architecture\nContent here.\nEOF"
	task := &orchestrator.Task{Hooks: orchestrator.StateHooks{Artifacts: "design", Track: "design"}}
	runner := newStateRunner(task, t.TempDir(), "myrig")
	if runner.track.designArchWritten {
		t.Fatal("should start false")
	}
	trackHandlers["design"](runner, heredoc, nil)
	if !runner.track.designArchWritten {
		t.Fatal("designArchWritten should be true after heredoc command")
	}
}

func TestDesignTrackHandler_setsDesignArchWrittenFromWriteTimestamp(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "myrig", "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMinimalDesignSPEC(t, rigDir)
	archPath := filepath.Join(rigDir, "architecture.md")
	archContent := []byte("# Architecture\n## Overview\nTest content for linkshelf.\n")
	if err := os.WriteFile(archPath, archContent, 0644); err != nil {
		t.Fatal(err)
	}
	task := &orchestrator.Task{Hooks: orchestrator.StateHooks{Artifacts: "design", Track: "design"}}
	runner := newStateRunner(task, dir, "myrig")
	cmd := "cat " + archPath
	trackHandlers["design"](runner, cmd, nil)
	if !runner.track.designArchWritten {
		t.Fatal("designArchWritten should be true from fileWriteThisRun fallback")
	}
}

func TestDesignAutoComplete_firesAfterHeredocWrite(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "myrig", "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMinimalDesignSPEC(t, rigDir)
	archPath := filepath.Join(rigDir, "architecture.md")
	bigContent := []byte("# Architecture for myrig\n## Overview\n" + strings.Repeat("x", 4000) + "\n## Requirements\n### backend-store\nReq.\n")
	if err := os.WriteFile(archPath, bigContent, 0644); err != nil {
		t.Fatal(err)
	}
	task := &orchestrator.Task{
		AllowedOutcomes: []string{"success", "failure"},
		Hooks:           orchestrator.StateHooks{Artifacts: "design", Track: "design"},
	}
	runner := newStateRunner(task, dir, "myrig")
	heredoc := "cat > myrig/mayor/rig/architecture.md <<'EOF'\n" + string(bigContent) + "\nEOF"
	trackHandlers["design"](runner, heredoc, nil)
	if !runner.track.designArchWritten {
		t.Fatal("designArchWritten should be true after heredoc")
	}
	o, _, ok := runner.tryAutoOutcome()
	if !ok || o != "success" {
		t.Fatalf("auto-complete should fire after heredoc + valid arch, got ok=%v outcome=%q", ok, o)
	}
}

func TestDesignAutoComplete_archWrittenButValidationFails(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "myrig", "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMinimalDesignSPEC(t, rigDir)
	archPath := filepath.Join(rigDir, "architecture.md")
	if err := os.WriteFile(archPath, []byte("tiny"), 0644); err != nil {
		t.Fatal(err)
	}
	task := &orchestrator.Task{
		AllowedOutcomes: []string{"success", "failure"},
		Hooks:           orchestrator.StateHooks{Artifacts: "design", Track: "design"},
	}
	runner := newStateRunner(task, dir, "myrig")
	runner.track.designArchWritten = true
	err := runner.validateArtifacts("success")
	if err == nil {
		t.Fatal("should fail validation for too-small architecture.md")
	}
	t.Logf("expected validation error: %v", err)
}

func TestExecuteTestPlanNativeEditOp_unifiedDiffFence(t *testing.T) {
	dir := t.TempDir()
	rigDir := filepath.Join(dir, "pwtest", "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0755); err != nil {
		t.Fatal(err)
	}
	tpPath := filepath.Join(rigDir, "TEST_PLAN.md")
	initial := strings.Join([]string{
		"# Test Plan",
		"",
		"### integration-test",
		"Bead ID: pw-cuh; pw-2os; pw-xbv; pw-vji",
		"Phase: integration-test",
		"Level: e2e",
		"Test file: pingapp/e2e/ping.spec.ts",
		"Scenarios: Start server and load page",
		"Assertions: Old assertion text " + strings.Repeat("x", 350),
		"",
	}, "\n")
	if err := os.WriteFile(tpPath, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}
	resp := strings.Join([]string{
		"EDIT: pwtest/mayor/rig/TEST_PLAN.md",
		"```diff",
		" ### integration-test",
		"-Bead ID: pw-cuh; pw-2os; pw-xbv; pw-vji",
		"+Bead ID: pw-cuh",
		"```",
	}, "\n")
	ops := parseOrchestratedNativeEdits(resp)
	if len(ops) != 1 || ops[0].kind != "edit" {
		t.Fatalf("expected 1 edit op, got %+v", ops)
	}
	task := &orchestrator.Task{
		Hooks: orchestrator.StateHooks{Track: "test_plan", NativeEditTools: true},
	}
	runner := newStateRunner(task, dir, "pwtest")
	out, err := runner.executeTestPlanNativeEditOp(ops[0], rigDir)
	if err != nil {
		t.Fatalf("executeTestPlanNativeEditOp error: %v (out=%s)", err, out)
	}
	if !runner.track.testPlanWriteOK {
		t.Fatal("expected testPlanWriteOK = true after native edit of TEST_PLAN.md")
	}
	updated, err := os.ReadFile(tpPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "Bead ID: pw-cuh\n") || strings.Contains(string(updated), "pw-2os") {
		t.Fatalf("updated TEST_PLAN.md did not apply diff: %s", string(updated))
	}
}

func TestValidateTestPlanArtifactsRejectsRepeatedTestFileRows(t *testing.T) {
	townRoot := t.TempDir()
	rig := "demo"
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	if err := os.MkdirAll(rigDir, 0o755); err != nil {
		t.Fatalf("MkdirAll rig dir: %v", err)
	}
	plan := `### week1-e2e
Requirement: search
Level: ui
Test file: tests/search.spec.ts
Bead ID: closed
Phase: week1-e2e

Test file: tests/deals.spec.ts
Bead ID: closed
Phase: week1-e2e
`
	if err := os.WriteFile(orchestrator.TestPlanPath(rigDir), []byte(plan), 0o644); err != nil {
		t.Fatalf("write TEST_PLAN.md: %v", err)
	}
	v := orchestrator.WorkflowValidation{
		MinTestPlanBytes: 1,
		DeliveryPhases: []orchestrator.DeliveryPhase{{
			ID:            "week1-e2e",
			RequiredFiles: []string{"tests/search.spec.ts", "tests/deals.spec.ts"},
		}},
	}
	errs := map[string]error{
		"test_plan":        validateTestPlanArtifacts(townRoot, rig, false, true, v),
		"test_plan_review": validateTestPlanReviewArtifacts(townRoot, rig, v),
	}
	for name, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "multiple `Test file:` rows") {
			t.Fatalf("%s validator error = %v, want repeated Test file rejection", name, err)
		}
	}
}
