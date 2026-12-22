package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

// needsOrchestratedScriptFile reports commands that must not be passed to sh -c as one line.
func needsOrchestratedScriptFile(cmd string) bool {
	return strings.Contains(cmd, "\n") || strings.Contains(cmd, "<<")
}

// truncateCmdForLog returns a shortened, single-line representation of a command for logging.
func truncateCmdForLog(cmd string, maxLen int) string {
	cmd = strings.Join(strings.Fields(cmd), " ")
	if len(cmd) <= maxLen {
		return cmd
	}
	return cmd[:maxLen-3] + "..."
}

// prepareOrchestratedScript turns a model CMD block into a bash script body.
func prepareOrchestratedScript(cmd string) string {
	body := unwrapBashLcMultiline(strings.TrimSpace(cmd))
	body = strings.ReplaceAll(body, `\$`, "$")
	body = normalizeHeredocDelimiters(body)
	body = rewriteMultilinePythonCToHeredoc(body)
	if os.Getenv("GT_DEBUG_SCRIPT") != "" {
		orchestratedPrintf("[DEBUG] after rewriteMultilinePythonCToHeredoc:\n%s\n---\n", body)
	}
	body = filterHallucinatedScriptLines(body)
	if os.Getenv("GT_DEBUG_SCRIPT") != "" {
		orchestratedPrintf("[DEBUG] after filterHallucinatedScriptLines:\n%s\n---\n", body)
	}
	body = scrubOrphanHeredocDelimiterLines(body)
	if os.Getenv("GT_DEBUG_SCRIPT") != "" {
		orchestratedPrintf("[DEBUG] after scrubOrphanHeredocDelimiterLines:\n%s\n---\n", body)
	}
	body = stripMarkdownFencesInHeredocScripts(body)
	if os.Getenv("GT_DEBUG_SCRIPT") != "" {
		orchestratedPrintf("[DEBUG] after stripMarkdownFencesInHeredocScripts:\n%s\n---\n", body)
	}
	return scrubOrphanBashLcQuoteLines(body)
}

func rewriteMultilinePythonCToHeredoc(cmd string) string {
	for _, quote := range []string{"\"", "'"} {
		re := regexp.MustCompile(`(?ms)(python3?\s+)-c\s*` + regexp.QuoteMeta(quote) + `\n([\s\S]*?)\n[ \t]*` + regexp.QuoteMeta(quote))
		cmd = re.ReplaceAllString(cmd, `$1- <<'PY'
$2
PY`)
	}
	return cmd
}

// stripMarkdownFencesInHeredocScripts removes ```lang / ``` wrappers inside heredoc bodies.
func stripMarkdownFencesInHeredocScripts(script string) string {
	lines := strings.Split(script, "\n")
	var out []string
	inBody := false
	var term string
	var bodyLines []string
	flushBody := func() {
		if len(bodyLines) == 0 {
			return
		}
		stripped := sanitizeNativeFileContent(strings.Join(bodyLines, "\n"))
		out = append(out, strings.Split(stripped, "\n")...)
		bodyLines = nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inBody {
			if trimmed == term {
				flushBody()
				out = append(out, line)
				inBody = false
				term = ""
				continue
			}
			bodyLines = append(bodyLines, line)
			continue
		}
		out = append(out, line)
		if t := detectHeredocTerm(line); t != "" {
			inBody = true
			term = t
			bodyLines = nil
		}
	}
	if inBody {
		flushBody()
	}
	return strings.Join(out, "\n")
}

// scrubOrphanBashLcQuoteLines drops stray wrapper quote lines left after unwrapBashLcMultiline
// (e.g. bash -lc 'cat <<'EOF' … EOF' leaves a lone ' line that breaks bash -e scripts).
func scrubOrphanBashLcQuoteLines(body string) string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if t == `'` || t == `"` {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// scrubOrphanHeredocDelimiterLines drops stray EOF/EOT/END lines the model emits after a closed heredoc.
func scrubOrphanHeredocDelimiterLines(body string) string {
	var out []string
	inHeredoc := false
	var term string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if inHeredoc {
			out = append(out, line)
			if trimmed == term {
				inHeredoc = false
				term = ""
			}
			continue
		}
		if t := detectHeredocTerm(line); t != "" {
			inHeredoc = true
			term = t
			out = append(out, line)
			continue
		}
		if isStandaloneHeredocDelimiter(trimmed) {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func isStandaloneHeredocDelimiter(s string) bool {
	t := strings.TrimSpace(s)
	switch strings.ToUpper(t) {
	case "EOF", "EOT", "END":
		return true
	}
	if isNativeEditEndMarker(t) || isOrchestratedNativeToolLine(t) {
		return true
	}
	return false
}

// benignPlanningShellNoise reports harmless planner mistakes (e.g. a lone EOF CMD after heredoc).
func benignPlanningShellNoise(cmd string, cmdErr error) bool {
	if cmdErr == nil {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(cmdErr, &exitErr) || exitErr.ExitCode() != 127 {
		return false
	}
	t := strings.TrimSpace(cmd)
	return isStandaloneHeredocDelimiter(t)
}

// filterHallucinatedScriptLines drops model junk glued onto shell scripts.
// Lines inside heredoc bodies (between <<'EOF' and EOF) are preserved verbatim.
func filterHallucinatedScriptLines(body string) string {
	var kept []string
	inHeredoc := false
	var heredocTerm string
	for _, line := range strings.Split(body, "\n") {
		// Track heredoc state — preserve all lines inside heredoc bodies
		if inHeredoc {
			kept = append(kept, line)
			if strings.TrimSpace(line) == heredocTerm {
				inHeredoc = false
				heredocTerm = ""
			}
			continue
		}
		if t := detectHeredocTerm(line); t != "" {
			inHeredoc = true
			heredocTerm = t
			kept = append(kept, line)
			continue
		}
		t := strings.TrimSpace(line)
		if isOrchestratedNativeToolLine(line) {
			continue
		}
		if strings.Contains(strings.ToUpper(t), "[TOOL_CALLS]") {
			continue
		}
		if looksLikeHallucinatedShellOutput(t) {
			continue
		}
		if looksLikeMarkdownStepLine(t) {
			continue
		}
		if outcomeJSONLeadingColonRE.MatchString(t) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// unwrapBashLcMultiline strips bash -lc '...' / "..." wrappers from multiline agent commands.
// Multiline heredocs often omit the closing wrapper quote; only strip a closing quote when
// it is the final character (or a lone quote line at the end).
func unwrapBashLcMultiline(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	const prefix = "bash -lc "
	if !strings.HasPrefix(cmd, prefix) {
		return cmd
	}
	inner := strings.TrimSpace(cmd[len(prefix):])
	if len(inner) == 0 {
		return inner
	}
	q := inner[0]
	if q != '\'' && q != '"' {
		return inner
	}
	inner = inner[1:]
	inner = strings.TrimSpace(inner)
	if len(inner) > 0 && inner[len(inner)-1] == q {
		inner = strings.TrimSpace(inner[:len(inner)-1])
	}
	lines := strings.Split(inner, "\n")
	for len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if last == string(q) {
			lines = lines[:len(lines)-1]
			continue
		}
		break
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func bashLcHeredocEOFMarker() string {
	// bash -lc quoting trick for a single-quoted EOF delimiter: <<'"'"'EOF'"'"'
	bashSingleQuote := string([]byte{'\'', '"', '\'', '"', '\''})
	return "<<" + bashSingleQuote + "EOF" + bashSingleQuote
}

func normalizeHeredocDelimiters(body string) string {
	plain := "<<" + "'" + "EOF" + "'"
	return strings.ReplaceAll(body, bashLcHeredocEOFMarker(), plain)
}

// isToolchainExecutionCommand reports shell commands that run pip/pytest/unittest (not file writes).
func isToolchainExecutionCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "<<") {
		return false
	}
	if strings.Contains(lower, "cat >") || strings.Contains(lower, "cat>>") {
		return false
	}
	if strings.Contains(lower, "-m pip") || strings.Contains(lower, "pip install") || strings.Contains(lower, "pip3 install") {
		return true
	}
	if strings.Contains(lower, "-m compileall") || strings.Contains(lower, "compileall") {
		return true
	}
	if strings.Contains(lower, "-m pytest") || strings.Contains(lower, "-m unittest") {
		return true
	}
	if strings.Contains(lower, "unittest") {
		return true
	}
	if strings.Contains(lower, "pytest") {
		return strings.Contains(lower, "cd ") || strings.Contains(lower, " -q") ||
			strings.Contains(lower, " -v") || strings.Contains(lower, " -k")
	}
	if orchestrator.IsPythonImportCheckCommand(cmd) {
		return true
	}
	if strings.Contains(lower, "go test") || strings.Contains(lower, "go run") ||
		strings.Contains(lower, "go build") || strings.Contains(lower, "go vet") ||
		strings.Contains(lower, "go mod") {
		return true
	}
	return false
}

var (
	goRunCmdServerMainRE = regexp.MustCompile(`\bgo\s+run\s+(\./)?cmd/([^/\s]+)/main\.go\b`)
	goRunMainRE          = regexp.MustCompile(`\bgo\s+run\s+(\./)?main\.go\b`)
)

// normalizeGoRunTarget rewrites direct file `go run main.go` / `go run cmd/<x>/main.go`
// invocations into package targets (`go run .` / `go run ./cmd/<x>`) so sibling files
// in package main compile together. It only rewrites unquoted shell command text —
// never quoted arguments (e.g. sed/perl/echo) or heredoc bodies (e.g. writing
// architecture.md / SPEC.md), so documentation edits keep SPEC launch commands verbatim.
func normalizeGoRunTarget(cmd string) string {
	if !goRunMainRE.MatchString(cmd) && !goRunCmdServerMainRE.MatchString(cmd) {
		return cmd
	}
	rewrite := func(s string) string {
		s = goRunCmdServerMainRE.ReplaceAllString(s, "go run ./cmd/$2")
		return goRunMainRE.ReplaceAllString(s, "go run .")
	}
	var out strings.Builder
	out.Grow(len(cmd))
	var unquoted strings.Builder
	flushUnquoted := func() {
		if unquoted.Len() > 0 {
			out.WriteString(rewrite(unquoted.String()))
			unquoted.Reset()
		}
	}

	inSingle := false
	inDouble := false
	heredocDelim := ""
	pendingHeredocDelim := ""

	i := 0
	for i < len(cmd) {
		// Inside a heredoc body: copy verbatim line by line until closing delimiter.
		if heredocDelim != "" {
			nl := strings.IndexByte(cmd[i:], '\n')
			var line, rest string
			if nl < 0 {
				line = cmd[i:]
				rest = ""
			} else {
				line = cmd[i : i+nl]
				rest = "\n"
			}
			out.WriteString(line)
			out.WriteString(rest)
			if strings.TrimSpace(line) == heredocDelim {
				heredocDelim = ""
			}
			if nl < 0 {
				break
			}
			i += nl + 1
			continue
		}

		ch := cmd[i]
		if inSingle {
			out.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			out.WriteByte(ch)
			if ch == '\\' && i+1 < len(cmd) {
				i++
				out.WriteByte(cmd[i])
			} else if ch == '"' {
				inDouble = false
			}
			i++
			continue
		}

		// Unquoted shell context.
		if ch == '\\' && i+1 < len(cmd) {
			unquoted.WriteByte(ch)
			i++
			unquoted.WriteByte(cmd[i])
			i++
			continue
		}
		if ch == '\'' {
			flushUnquoted()
			inSingle = true
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '"' {
			flushUnquoted()
			inDouble = true
			out.WriteByte(ch)
			i++
			continue
		}
		// Detect heredoc operator `<<` (not `<<<` here-string).
		if ch == '<' && i+1 < len(cmd) && cmd[i+1] == '<' && (i+2 >= len(cmd) || cmd[i+2] != '<') {
			j := i + 2
			if j < len(cmd) && cmd[j] == '-' {
				j++
			}
			for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
				j++
			}
			delimStart := j
			if j < len(cmd) && (cmd[j] == '\'' || cmd[j] == '"') {
				q := cmd[j]
				j++
				delimStart = j
				for j < len(cmd) && cmd[j] != q {
					j++
				}
				if delim := cmd[delimStart:j]; delim != "" {
					pendingHeredocDelim = delim
				}
			} else {
				for j < len(cmd) && !strings.ContainsRune(" \t\r\n;|&<>()", rune(cmd[j])) {
					j++
				}
				if delim := strings.TrimPrefix(cmd[delimStart:j], `\`); delim != "" {
					pendingHeredocDelim = delim
				}
			}
			unquoted.WriteString("<<")
			i += 2
			continue
		}
		if ch == '\n' && pendingHeredocDelim != "" {
			unquoted.WriteByte(ch)
			flushUnquoted()
			heredocDelim = pendingHeredocDelim
			pendingHeredocDelim = ""
			i++
			continue
		}
		unquoted.WriteByte(ch)
		i++
	}
	flushUnquoted()
	return out.String()
}

// extractGoRunTarget parses out the go run target (e.g. ./cmd/taskboard or .) from a command line.
func extractGoRunTarget(cmd string) string {
	parts := strings.Fields(cmd)
	for i, p := range parts {
		token := strings.TrimLeft(p, "([{\"'`")
		if token == "go" && i+1 < len(parts) && strings.Trim(parts[i+1], `"'`) == "run" && i+2 < len(parts) {
			target := strings.TrimRight(parts[i+2], ")]};\"'`")
			if strings.HasPrefix(target, "cmd/") || strings.HasPrefix(target, "./cmd/") {
				if !strings.HasPrefix(target, "./") {
					target = "./" + target
				}
				return "go run " + target
			}
			if target == "." || target == "./" || target == "main.go" || target == "./main.go" {
				return "go run ."
			}
		}
	}
	return ""
}

// isGoDevServerSmokeCommand reports go run ./cmd/... (with or without curl).
// Also detects go run . or go run ./ for flat-layout projects (e.g., helloapi).
func isGoDevServerSmokeCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "go run") && (strings.Contains(lower, "cmd/") || strings.Contains(lower, "cmd\\")) {
		return true
	}
	parts := strings.Fields(lower)
	for i, p := range parts {
		token := strings.TrimLeft(p, "([{\"'`")
		if token == "go" && i+1 < len(parts) && strings.Trim(parts[i+1], `"'`) == "run" && i+2 < len(parts) {
			runArg := strings.TrimRight(parts[i+2], ")]};\"'`")
			if runArg == "." || runArg == "./" || runArg == "main.go" || runArg == "./main.go" {
				return true
			}
		}
	}
	return false
}

// isDevServerSmokeCommand reports Go or Python local server CMDs that gt-agent can rewrite to doc-derived curls.
func isDevServerSmokeCommand(cmd string) bool {
	return orchestrator.IsDevServerSmokeCommand(cmd)
}

// wrapStrictBashSmoke prefixes agent-invented go run+curl chains with set -euo pipefail
// so a failed probe (e.g. GET / 404) cannot be masked by a later passing curl (GT-VERIFY-003).
func wrapStrictBashSmoke(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return cmd
	}
	lower := strings.ToLower(cmd)
	if strings.HasPrefix(lower, "set -e") {
		return cmd
	}
	return "set -euo pipefail; " + cmd
}

// writesRequirementsFile reports commands that create/overwrite requirements.txt (heredoc or redirect).
func writesRequirementsFile(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "requirements.txt") &&
		(strings.Contains(lower, "<<") || strings.Contains(lower, "cat >") || strings.Contains(lower, "cat>>"))
}

// layoutRelativeTools are shell file-check/path tools recognized as layout-relative when the
// command already cds into layout_root. Test -s/-x included because python_workflow emits
// `test -s <layout>/...` for non-Python artifacts; without the cd prefix those run from town root.
var layoutRelativeTools = []string{"test -f", "test -d", "test -e", "test -s", "test -x", "test -n", "mkdir", "wc -c", "wc -l", "ls ", "cat ", "head ", "tail ", "rm ", "touch "}

// layoutRelativePathTools are shell file-check/path tools recognized as layout-relative when the
// command references layout_root/ paths without any cd into mayor/rig (orchestrated cwd is town root).
var layoutRelativePathTools = []string{"test -f", "test -d", "test -e", "test -s", "test -x", "test -n", "mkdir", "wc -c", "wc -l"}

// isLayoutRelativeShellCommand reports shell file checks and mkdir/cat paths that use layout_root
// without cd into mayor/rig (orchestrated cwd is town root).
func isLayoutRelativeShellCommand(cmd, rig, layout string) bool {
	layout = strings.Trim(strings.TrimSpace(layout), "/")
	if layout == "" {
		return false
	}
	if commandHasMayorRigCD(cmd, rig) {
		return false
	}
	lower := strings.ToLower(cmd)
	layoutLower := strings.ToLower(layout)
	if commandHasLayoutCD(cmd, layout) {
		for _, tool := range layoutRelativeTools {
			if strings.Contains(lower, tool) {
				return true
			}
		}
		return strings.Contains(lower, "&&")
	}
	for _, prefix := range []string{layoutLower + "/", "./" + layoutLower + "/"} {
		if strings.Contains(lower, prefix) {
			for _, tool := range layoutRelativePathTools {
				if strings.Contains(lower, tool) {
					return true
				}
			}
		}
	}
	// Venv paths (.venv/) are at mayor/rig level, not under layout_root.
	// Commands referencing .venv/ need cd to mayor/rig to resolve correctly.
	if strings.Contains(lower, ".venv/") {
		for _, tool := range layoutRelativeTools {
			if strings.Contains(lower, tool) {
				return true
			}
		}
	}
	return false
}

// rewriteUnittestToWorkdir prepends cd into mayor/rig (and layout_root for Go modules) when omitted.
func rewriteUnittestToWorkdir(cmd, rig string, v orchestrator.WorkflowValidation) (string, bool) {
	return rewriteUnittestToWorkdirAtTownRoot(cmd, rig, "", v)
}

func rewriteUnittestToWorkdirAtTownRoot(cmd, rig, townRoot string, v orchestrator.WorkflowValidation) (string, bool) {
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	layoutDir := filepath.Join(rigMayorRigPath(rig), layout)
	if townRoot != "" {
		layoutDir = filepath.Join(rigMayorRigDir(townRoot, rig), layout)
	}
	// An explicit npm --prefix is relative to mayor/rig. The workflow may also
	// contain Go phases, but that must not move this command into the Go module.
	if layout != "" && layout != "." && !strings.Contains(cmd, "<<") && (strings.HasPrefix(strings.TrimSpace(cmd), "cd ") || strings.HasPrefix(strings.TrimSpace(cmd), "npm ")) {
		prefixRE := regexp.MustCompile(`(?:^|&&|;)\s*npm\s+--prefix(?:=|\s+)["']?` + regexp.QuoteMeta(layout) + `["']?(?:\s|$)`)
		if prefixRE.MatchString(cmd) {
			root := rigMayorRigPath(rig)
			rest := strings.TrimSpace(cmd)
			if strings.HasPrefix(rest, "cd ") {
				if !commandHasMayorRigCD(rest, rig) && !commandHasLayoutCD(rest, layout) {
					return cmd, false
				}
				rest = stripFirstCDPrefix(rest)
			}
			rest = stripCDLayoutPrefix(rest, layout)
			fixed := "cd " + root + " && " + strings.TrimSpace(rest)
			return fixed, fixed != cmd
		}
	}
	if !isToolchainExecutionCommand(cmd) && !isLayoutRelativeShellCommand(cmd, rig, layout) {
		return cmd, false
	}
	// Profile-relative "cd linkshelf && go run …" smoke must not get a second prefix; bare
	// "go run ./cmd/server" from town root still needs cd into layout_root (see goLayout test).
	// Doc-derived smoke shells embed their own `cd '<workDir>'`, so never re-prefix them.
	if orchestrator.IsProfileDerivedSmokeCommand(cmd) {
		return cmd, false
	}
	if isDevServerSmokeCommand(cmd) && (commandHasMayorRigCD(cmd, rig) || commandHasLayoutCD(cmd, layout)) {
		return cmd, false
	}
	// Rewriting cd for a command that creates a symlink with a relative target
	// would break path resolution (e.g. ln -sfn ../../web web).
	if hasSymlinkWithRelativeTarget(cmd) {
		return cmd, false
	}
	changed := false
	if !orchestrator.IsPythonImportCheckCommand(cmd) {
		if fixed := orchestrator.NormalizePytestCommand(cmd); fixed != cmd {
			cmd = fixed
			changed = true
		}
	}
	if fixed := orchestrator.NormalizePipCommand(cmd); fixed != cmd {
		cmd = fixed
		changed = true
	}
	if fixed, ok := rewritePythonEditableInstallToLayout(cmd, rig, layout, v); ok {
		return fixed, fixed != cmd
	}
	// Strip source .venv/bin/activate && — the cd rewrite below may change the
	// working directory, so the venv path must be recomputed relative to workPath.
	venvActivate := ""
	if strings.Contains(cmd, "venv") && strings.Contains(cmd, "activate") {
		re := regexp.MustCompile(`(?:(?:\.|source)\s+)?\S*venv/\S*activate\s*&&\s*`)
		if m := re.FindString(cmd); m != "" {
			venvActivate = strings.TrimSpace(m[:len(m)-3]) // strip trailing "&&"
			cmd = re.ReplaceAllString(cmd, "")
			changed = true
		}
	}
	// Strip hallucinated venv python paths with relative (../) or absolute (/) prefixes.
	// Only strip paths like ../.venv/bin/python3 or /home/user/.venv/bin/python3,
	// NOT valid .venv/bin/python3 (relative to workdir) which rewritePythonCmd handles.
	if orchestrator.WorkflowUsesPython(v) {
		rePy := regexp.MustCompile(`(^|\s|&&|\||;)(?:(?:\.\.[\/]|\/)\S*venv/\S*python3?)(\s+)`)
		if rePy.MatchString(cmd) {
			cmd = rePy.ReplaceAllString(cmd, "${1}python3${2}")
			changed = true
		}
	}
	// In project_setup, force pip install to use the venv python so packages
	// land in .venv/ and the verify (import pytest) succeeds.
	// Don't rewrite pip install --upgrade pip (targets system pip, not venv).
	if orchestrator.WorkflowUsesPython(v) &&
		strings.Contains(strings.ToLower(cmd), "pip install") &&
		!strings.Contains(strings.ToLower(cmd), "--upgrade pip") &&
		!strings.Contains(cmd, ".venv/") && !strings.Contains(cmd, "venv/") {
		if venvPy := v.PythonVenvRelDir() + "/bin/python3"; !strings.Contains(cmd, venvPy) {
			cmd = strings.Replace(cmd, "python3 -m pip", venvPy+" -m pip", 1)
			changed = true
		}
	}
	mayorRig := rigMayorRigPath(rig)
	layoutShell := isLayoutRelativeShellCommand(cmd, rig, layout)
	// Python venv lives under mayor/rig only — never cd into layout_root for pip/pytest/compileall.
	workPath := mayorRig
	if orchestrator.WorkflowUsesGo(v) || (layout != "" && layoutShell) {
		workPath = orchestrator.GoModuleWorkPathRelative(mayorRig, layout)
	}
	if !commandHasMayorRigCD(cmd, rig) {
		// Strip wrong <rig>/ prefix from cd targets (e.g. "cd finally/frontend" → "cd frontend")
		// before prepending mayor/rig. The LLM often generates <rig>-prefixed paths.
		stripped := stripVerifyRigPrefix(cmd, rig)
		if stripped != cmd {
			cmd = stripped
			changed = true
		}
		if !commandHasLayoutCD(cmd, layout) {
			cmd = "cd " + workPath + " && " + stripLeadingCDDot(strings.TrimSpace(cmd))
			changed = true
		} else if layout != "" && layout != "." {
			// Profile verify uses bare "cd layout" (mayor/rig-relative); orchestrated cwd is town root.
			rest := stripRedundantLayoutCD(stripFirstCDPrefix(cmd), workPath, layout)
			if !orchestrator.WorkflowUsesGo(v) {
				rest = stripCDLayoutPrefix(rest, layout)
				rest = adjustPytestPathsAfterLayoutStrip(rest, layout, layoutDir)
			}
			cmd = "cd " + workPath + " && " + rest
			changed = true
		}
	} else if !orchestrator.WorkflowUsesGo(v) && layout != "" && layout != "." &&
		commandHasMayorRigCD(cmd, rig) && commandHasLayoutCD(cmd, layout) {
		// Python: cd path includes layout subdir but .venv lives at mayor/rig only.
		// Strip layout cd so paths resolve correctly (no double defender/defender/...).
		if !strings.Contains(strings.ToLower(cmd), "-r ") {
			rest := stripRedundantLayoutCD(stripFirstCDPrefix(cmd), mayorRig, layout)
			rest = stripCDLayoutPrefix(rest, layout)
			rest = adjustPytestPathsAfterLayoutStrip(rest, layout, layoutDir)
			cmd = "cd " + mayorRig + " && " + rest
			changed = true
		}
	} else if orchestrator.WorkflowUsesGo(v) && layout != "" && layout != "." &&
		commandHasMayorRigCD(cmd, rig) && !commandHasLayoutCD(cmd, layout) {
		// Already under mayor/rig but not in layout module dir — one cd to module root.
		rest := stripRedundantLayoutCD(stripFirstCDPrefix(cmd), workPath, layout)
		rest = stripMayorRigCDCmd(rest, rig)
		cmd = "cd " + workPath + " && " + rest
		changed = true
	} else if orchestrator.WorkflowUsesGo(v) && layout != "" && layout != "." &&
		commandHasMayorRigCD(cmd, rig) && commandHasLayoutCD(cmd, layout) {
		firstRest := stripFirstCDPrefix(cmd)
		// Only collapse when "cd <layout>" immediately follows "cd <mayor/rig>".
		// If there are intermediate commands before "cd <layout>", the command already manages its own directory transitions.
		if startsWithCDLayout(firstRest, layout) {
			rest := stripCDLayoutPrefix(firstRest, layout)
			rest = stripMayorRigCDCmd(rest, rig)
			cmd = "cd " + workPath + " && " + strings.TrimSpace(rest)
			changed = true
		}
	}
	if orchestrator.WorkflowUsesGo(v) && isCommandCWDInLayout(cmd, workPath, layout) {
		prefix, suffix := splitBeforeParentCD(cmd)
		normalized := orchestrator.NormalizeGoLayoutPackagePaths(prefix, workPath, layout) + suffix
		if normalized != cmd {
			cmd = normalized
			changed = true
		}
	}
	if layout != "" && layout != "." {
		cmd = normalizeRigPrefixShellPaths(cmd, rig, layout)
		// Only strip layout/ prefix when the command actually begins execution in the layout root,
		// and never strip layout/ prefixes after a `cd ..` that exits the layout directory.
		if isCommandCWDInLayout(cmd, workPath, layout) {
			prefix, suffix := splitBeforeParentCD(cmd)
			normalized := normalizeLayoutShellPaths(prefix, layout) + suffix
			if normalized != cmd {
				cmd = normalized
				changed = true
			}
		}
	}
	// Re-add venv activation after cd rewrite — path must be relative to workPath.
	// Insert AFTER any cd commands so venv resolves from the correct directory.
	if venvActivate != "" && orchestrator.WorkflowUsesPython(v) && v.UsesPythonVenv() {
		venvRel := v.PythonVenvRelDir()
		// If workPath is the rig root (mayor/rig), venv is at .venv relative to cwd.
		// If workPath ends with layout, venv is under layout — use bare .venv relative to cwd.
		if workPath == mayorRig {
			venvRel = ".venv"
		} else if layout != "" && layout != "." && strings.HasSuffix(strings.Trim(workPath, "/"), layout) {
			venvRel = ".venv"
		}
		venvCmd := ". " + venvRel + "/bin/activate"
		// Find the end of the cd chain and insert venv activation after it.
		// e.g., "cd foo && cd bar && pytest" → "cd foo && cd bar && . .venv/bin/activate && pytest"
		if cdEnd := findCDChainEnd(cmd); cdEnd > 0 {
			cmd = cmd[:cdEnd] + venvCmd + " && " + cmd[cdEnd:]
		} else {
			cmd = venvCmd + " && " + cmd
		}
		changed = true
	}
	return cmd, changed
}

func rewritePythonEditableInstallToLayout(cmd, rig, layout string, v orchestrator.WorkflowValidation) (string, bool) {
	lower := strings.ToLower(cmd)
	if !orchestrator.WorkflowUsesPython(v) || layout == "" || layout == "." ||
		strings.Contains(cmd, "<<") || !commandHasLayoutCD(cmd, layout) ||
		!strings.Contains(lower, "pip install") ||
		!regexp.MustCompile(`(?i)(?:^|[;&|]\s*)(?:\S*python3?\s+-m\s+)?pip\s+install\b[^;&|]*\s(?:-e|--editable|-r|--requirement)(?:=|\s)`).MatchString(cmd) {
		return cmd, false
	}

	venvFromLayout, err := filepath.Rel(filepath.FromSlash(layout), filepath.FromSlash(v.PythonVenvRelDir()))
	if err != nil {
		return cmd, false
	}
	venvPython := filepath.ToSlash(filepath.Join(venvFromLayout, "bin", "python3"))
	if !commandHasMayorRigCD(cmd, rig) {
		cmd = "cd " + rigMayorRigPath(rig) + " && " + strings.TrimSpace(cmd)
	}
	pythonModuleCommand := regexp.MustCompile(`(?i)(^|&&\s*)(?:\S*/)?python3?(\s+-m\s+(?:pip|pytest)\b)`)
	cmd = pythonModuleCommand.ReplaceAllString(cmd, "${1}"+venvPython+"${2}")
	return cmd, true
}

// findCDChainEnd returns the index after the last "&&" in a leading cd chain.
// e.g., "cd foo && cd bar && pytest" → index after "cd foo && cd bar && "
func findCDChainEnd(cmd string) int {
	lower := strings.ToLower(cmd)
	idx := 0
	for {
		// Find next "cd " at the start or after "&& "
		cdIdx := -1
		if idx == 0 && strings.HasPrefix(lower[idx:], "cd ") {
			cdIdx = idx
		} else {
			// Look for "&& cd " or "&& cd\t" or "&& cd\n"
			afterAnd := strings.Index(lower[idx:], "&& cd ")
			if afterAnd < 0 {
				afterAnd = strings.Index(lower[idx:], "&&\tcd ")
			}
			if afterAnd >= 0 {
				cdIdx = idx + afterAnd + 4 // skip "&& "
			}
		}
		if cdIdx < 0 {
			break
		}
		// Find the end of this cd command (&& or end of string)
		cdEnd := strings.Index(lower[cdIdx:], " && ")
		if cdEnd < 0 {
			// Check if there's more after the cd path
			spaceIdx := strings.Index(lower[cdIdx+3:], " ")
			if spaceIdx >= 0 {
				// There's more after the cd path — this is the last cd in the chain
				idx = cdIdx + 3 + spaceIdx + 1
				break
			}
			// cd is the entire command
			return len(cmd)
		}
		idx = cdIdx + cdEnd + 4 // skip " && "
	}
	return idx
}

// normalizeLayoutShellPaths strips redundant layout_root/ prefixes after cd into the module workdir.
func normalizeLayoutShellPaths(cmd, layout string) string {
	layout = strings.Trim(strings.TrimSpace(layout), "/")
	if layout == "" {
		return cmd
	}
	for _, needle := range []string{layout + "/", "./" + layout + "/"} {
		for _, tool := range []string{"mkdir -p ", "test -f ", "test -d ", "test -e ", "test -s ", "test -x ", "test -n ", "wc -c ", "wc -l ", "cat ", "head ", "tail "} {
			cmd = strings.ReplaceAll(cmd, tool+needle, tool)
		}
	}
	// Strip layout/ prefix from space-separated paths in commands like:
	// "wc -c frontend/package.json finally/frontend/tsconfig.json"
	// After cd into layout root, "finally/frontend/tsconfig.json" should be "frontend/tsconfig.json".
	// Only strip when layout/ is a redundant prefix, not when it's part of a nested path like layout/layout/.
	cmd = stripLayoutPrefixFromSpaceSeparatedPaths(cmd, layout)
	return cmd
}

// splitBeforeParentCD splits a shell command at the first `cd ..` so layout-relative
// path stripping does not mutate paths that intentionally run from the parent directory.
func splitBeforeParentCD(cmd string) (string, string) {
	if idx := strings.Index(cmd, "cd .."); idx >= 0 {
		return cmd[:idx], cmd[idx:]
	}
	return cmd, ""
}

// stripLayoutPrefixFromSpaceSeparatedPaths strips layout/ prefix from space-separated file paths.
// Only strips when the prefix is redundant (after cd into layout root).
// Does NOT strip when the path is layout/layout/... (legitimate nested path).
func stripLayoutPrefixFromSpaceSeparatedPaths(cmd, layout string) string {
	layout = strings.Trim(strings.TrimSpace(layout), "/")
	if layout == "" {
		return cmd
	}
	// Split command into parts and strip layout/ prefix from file paths
	parts := strings.Fields(cmd)
	changed := false
	for i, part := range parts {
		// Skip shell operators and environment variables
		if part == "&&" || part == ";" || part == "|" || part == ">" || part == "<" ||
			strings.HasPrefix(part, "$") || strings.HasPrefix(part, "export") ||
			strings.HasPrefix(part, "cd") || strings.HasPrefix(part, "bash") {
			continue
		}
		// Strip layout/ prefix from file paths
		for _, prefix := range []string{layout + "/", "./" + layout + "/"} {
			if strings.HasPrefix(part, prefix) {
				rest := part[len(prefix):]
				// Do NOT strip if the path is layout/layout/... (legitimate nested path)
				// e.g., tasklist/tasklist/__init__.py should NOT become tasklist/__init__.py
				if strings.HasPrefix(rest, layout+"/") || strings.HasPrefix(rest, "./"+layout+"/") {
					continue
				}
				parts[i] = rest
				changed = true
				break
			}
		}
	}
	if changed {
		return strings.Join(parts, " ")
	}
	return cmd
}

// normalizeRigPrefixShellPaths strips `rig/mayor/rig/` prefixes from file paths
// when the workdir has been set to `rig/mayor/rig/layout/`. Without this, commands like
// `wc -l testgt3/mayor/rig/linkshelf/web/index.html` resolve double-nested under that workdir.
func normalizeRigPrefixShellPaths(cmd, rig, layout string) string {
	rig = strings.TrimSpace(rig)
	layout = strings.Trim(filepath.ToSlash(strings.TrimSpace(layout)), "/")
	if rig == "" || layout == "" {
		return cmd
	}
	prefix := rig + "/mayor/rig/"
	for _, tool := range []string{"ls -la ", "ls -l ", "ls ", "cat ", "wc -l ", "wc -c ", "head ", "tail ", "test -f ", "test -d ", "test -e ", "test -s ", "test -x ", "test -n "} {
		cmd = strings.ReplaceAll(cmd, tool+prefix, tool)
	}
	return cmd
}

// stripLeadingCDDot removes a leading "cd . &&" when mayor/rig workdir is prepended separately.
var uvicornServerStartRE = regexp.MustCompile(`(?i)\buvicorn\s+\S+:\S+`)

func isUvicornCommand(cmd string) bool {
	// Only treat as uvicorn if it appears as a real server command
	// (`uvicorn module:app`, `python -m uvicorn module:app`), not as a
	// string literal in echo/cat/pip output or a requirements line.
	// A smoke chain may legitimately interleave `echo ""` between curls to
	// print status codes — that must not disqualify the uvicorn start.
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "uvicorn") {
		return false
	}
	for _, literal := range []string{
		"'uvicorn", `"uvicorn`, // quoted literal (echo/pkill/cat)
		"echo uvicorn", "cat uvicorn", "pip install uvicorn", "pip3 install uvicorn",
		"uvicorn==", "uvicorn[", // requirements / extras notation
	} {
		if strings.Contains(lower, literal) {
			return false
		}
	}
	// A genuine server start invokes uvicorn with a module:app target.
	return uvicornServerStartRE.MatchString(lower)
}

func isInsideSubshell(cmd string, idx int) bool {
	depth := 0
	for i := 0; i < idx && i < len(cmd); i++ {
		if cmd[i] == '(' {
			depth++
		} else if cmd[i] == ')' && depth > 0 {
			depth--
		}
	}
	return depth > 0
}

func stripCDLayoutPrefix(cmd, layout string) string {
	layout = strings.Trim(strings.TrimSpace(layout), "/")
	if layout == "" {
		return cmd
	}
	lower := strings.ToLower(cmd)
	for _, pat := range []string{
		"cd " + layout + " && ",
		"cd ./" + layout + " && ",
		"cd " + layout + "/ && ",
	} {
		if idx := strings.Index(lower, pat); idx >= 0 && !isInsideSubshell(cmd, idx) {
			return strings.TrimSpace(cmd[:idx] + cmd[idx+len(pat):])
		}
	}
	// cd layout/subdir/something && — strip to just the remaining command.
	for _, prefix := range []string{"cd " + layout + "/"} {
		if idx := strings.Index(lower, prefix); idx >= 0 && !isInsideSubshell(cmd, idx) {
			rest := cmd[idx+len(prefix):]
			if sIdx := strings.Index(rest, " && "); sIdx >= 0 {
				return strings.TrimSpace(cmd[:idx] + rest[sIdx+4:])
			}
		}
	}
	return cmd
}

func stripLeadingCDDot(cmd string) string {
	trimmed := strings.TrimSpace(cmd)
	lower := strings.ToLower(trimmed)
	for _, p := range []string{"cd . && ", "cd ./ && "} {
		if strings.HasPrefix(lower, p) {
			return strings.TrimSpace(trimmed[len(p):])
		}
	}
	return trimmed
}

// stripRedundantLayoutCD drops embedded "cd layout" when workPath already ends in layout.
func stripRedundantLayoutCD(cmd, workPath, layout string) string {
	layout = strings.Trim(filepath.ToSlash(strings.TrimSpace(layout)), "/")
	wp := strings.Trim(filepath.ToSlash(strings.TrimSpace(workPath)), "/")
	if layout == "" || wp == "" || !strings.HasSuffix(wp, layout) {
		return strings.TrimSpace(cmd)
	}
	for _, pat := range []string{
		"&& cd " + layout + " && ",
		"&& cd ./" + layout + " && ",
	} {
		cmd = strings.ReplaceAll(cmd, pat, "&& ")
	}
	return strings.TrimSpace(cmd)
}

// stripMayorRigCDCmd removes non-leading "&& cd <rig>/mayor/rig" from the command body
// so a subsequent prepended cd into the layout subdir does not chain two relative cd's.
func stripMayorRigCDCmd(cmd, rig string) string {
	mayorRig := strings.ToLower(rigMayorRigPath(rig))
	if mayorRig == "" {
		return cmd
	}
	// Match "&& cd <mayor/rig>" optionally followed by " && ".
	pat := "&& cd " + mayorRig
	for {
		lower := strings.ToLower(cmd)
		idx := strings.Index(lower, pat)
		if idx < 0 {
			break
		}
		after := cmd[idx+len(pat):]
		if strings.HasPrefix(after, " && ") {
			cmd = cmd[:idx] + " && " + after[4:]
		} else {
			cmd = cmd[:idx] + after
		}
	}
	return strings.TrimSpace(cmd)
}

// stripFirstCDPrefix removes a leading "cd <path> &&" so rewrite can replace with one module cd.
func stripFirstCDPrefix(cmd string) string {
	trimmed := strings.TrimSpace(cmd)
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "cd ") {
		return trimmed
	}
	if idx := strings.Index(lower, " && "); idx >= 0 {
		return strings.TrimSpace(trimmed[idx+4:])
	}
	return ""
}

// commandHasLayoutCD reports whether cmd has a top-level "cd <layout>" command (not inside subshells and not part of cd <rig>/mayor/rig).
func commandHasLayoutCD(cmd, layout string) bool {
	layout = strings.Trim(strings.TrimSpace(layout), "/")
	if layout == "" {
		return false
	}
	lower := strings.ToLower(cmd)
	layoutLower := strings.ToLower(layout)
	// Match "cd layout" or "cd ./layout" followed by " && " or end of string
	// but NOT when it's part of "cd <rig>/mayor/rig" (combined path) and NOT inside subshell (...).
	patterns := []string{
		"cd " + layoutLower + " && ",
		"cd " + layoutLower + " ",
		"cd ./" + layoutLower + " && ",
		"cd ./" + layoutLower + " ",
	}
	for _, p := range patterns {
		searchStart := 0
		for {
			idx := strings.Index(lower[searchStart:], p)
			if idx < 0 {
				break
			}
			pos := searchStart + idx
			searchStart = pos + len(p)
			if strings.Contains(lower[pos:], p+"mayor/rig") {
				continue
			}
			if !isInsideSubshell(cmd, pos) {
				return true
			}
		}
	}
	// Also check top-level "/layout &&" patterns (e.g. in complex chains, not inside subshell)
	pat := "/" + layoutLower + " &&"
	searchStart := 0
	for {
		idx := strings.Index(lower[searchStart:], pat)
		if idx < 0 {
			break
		}
		pos := searchStart + idx
		searchStart = pos + len(pat)
		if !isInsideSubshell(cmd, pos) {
			return true
		}
	}
	return false
}

// startsWithCDLayout reports whether cmd begins immediately with a cd into the layout directory.
func startsWithCDLayout(cmd, layout string) bool {
	trimmed := strings.TrimSpace(cmd)
	layout = strings.Trim(strings.TrimSpace(layout), "/")
	if layout == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	layoutLower := strings.ToLower(layout)
	prefixes := []string{
		"cd " + layoutLower + " &&",
		"cd " + layoutLower + ";",
		"cd " + layoutLower + " ",
		"cd ./" + layoutLower + " &&",
		"cd ./" + layoutLower + ";",
		"cd ./" + layoutLower + " ",
		"cd " + layoutLower + "/ &&",
		"cd " + layoutLower + "/;",
		"cd " + layoutLower + "/ ",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

// isCommandCWDInLayout reports whether cmd starts with an explicit cd into the layout root workPath.
func isCommandCWDInLayout(cmd, workPath, layout string) bool {
	trimmed := strings.TrimSpace(cmd)
	wp := strings.Trim(filepath.ToSlash(strings.TrimSpace(workPath)), "/")
	layout = strings.Trim(filepath.ToSlash(strings.TrimSpace(layout)), "/")
	if layout == "" || wp == "" || !strings.HasSuffix(wp, layout) {
		return false
	}
	if strings.HasPrefix(trimmed, "cd "+wp+" &&") || strings.HasPrefix(trimmed, "cd "+wp+";") ||
		strings.HasPrefix(trimmed, "cd "+layout+" &&") || strings.HasPrefix(trimmed, "cd "+layout+";") ||
		strings.HasPrefix(trimmed, "cd ./"+layout+" &&") || strings.HasPrefix(trimmed, "cd ./"+layout+";") {
		return true
	}
	return false
}

// commandHasMayorRigCD reports whether cmd already cds into the rig mayor/rig worktree.
func commandHasMayorRigCD(cmd, rig string) bool {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "cd ") {
		return false
	}
	work := strings.ToLower(rigMayorRigPath(rig))
	if strings.Contains(lower, "cd "+work) {
		return true
	}
	// Model may use ~/gt/<rig>/mayor/rig or $GT_ROOT/<rig>/mayor/rig or just "cd <rig>".
	if strings.Contains(lower, "/mayor/rig") {
		rigLower := strings.ToLower(strings.TrimSpace(rig))
		if rigLower != "" && (strings.Contains(lower, rigLower+"/mayor/rig") || strings.Contains(lower, "$gt_root/"+rigLower+"/mayor/rig")) {
			return true
		}
	}
	// Bare "cd <rig>" from rig root (some profiles use this)
	rigLower := strings.ToLower(strings.TrimSpace(rig))
	if rigLower != "" {
		cdRig := "cd " + rigLower
		if strings.Contains(lower, cdRig+" ") || strings.Contains(lower, cdRig+"&&") || strings.Contains(lower, cdRig+" &&") {
			return true
		}
	}
	return false
}

// commandHasRigPathContext reports whether cmd already references the rig tree (full paths or cd into mayor/rig).
func commandHasRigPathContext(cmd, rig string) bool {
	if commandHasMayorRigCD(cmd, rig) {
		return true
	}
	rigLower := strings.ToLower(strings.TrimSpace(rig))
	if rigLower == "" {
		return false
	}
	lower := strings.ToLower(cmd)
	// Only consider as "has rig context" if the command references the rig path
	// correctly (e.g., "finally/mayor/rig" or "$GT_ROOT/finally").
	// Bare "finally/" without "mayor/rig" is a bare layout path that needs cd mayor/rig prepended.
	// EXCEPTION: layout-relative paths (e.g., "finally/.gitignore") used in verify
	// commands should run from town root, so don't prepend cd mayor/rig for them.
	if strings.HasPrefix(lower, rigLower+"/") {
		return true
	}
	return strings.Contains(lower, rigLower+"/mayor/rig") ||
		strings.Contains(lower, rigLower+"/mayor/") ||
		strings.Contains(lower, "$gt_root/"+rigLower)
}

// rewriteQALayoutVerifyCommand fixes common QA agent mistakes: cd layout from town root,
// or cd layout && cd mayor/rig before go mod/test verify.
func rewriteQALayoutVerifyCommand(cmd, rig string, v orchestrator.WorkflowValidation) (string, bool) {
	layout := strings.Trim(filepath.ToSlash(strings.TrimSpace(v.LayoutRoot)), "/")
	if layout == "" || layout == "." {
		return cmd, false
	}
	mayorRig := rigMayorRigPath(rig)
	modulePath := orchestrator.GoModuleWorkPathRelative(mayorRig, layout)
	trimmed := strings.TrimSpace(cmd)
	lower := strings.ToLower(trimmed)

	badPrefix := "cd " + layout + " && cd " + mayorRig + " && "
	if strings.HasPrefix(lower, strings.ToLower(badPrefix)) {
		rest := strings.TrimSpace(trimmed[len(badPrefix):])
		return "cd " + modulePath + " && " + rest, true
	}
	goodPrefix := "cd " + layout + " && "
	if strings.HasPrefix(lower, strings.ToLower(goodPrefix)) && !commandHasMayorRigCD(trimmed, rig) {
		rest := strings.TrimSpace(trimmed[len(goodPrefix):])
		return "cd " + modulePath + " && " + rest, true
	}
	return cmd, false
}

// rewriteQAMayorRigPrefix prepends mayor/rig (and BEADS_DIR for bd) when QA uses bare relative paths.
// gt-agent cwd is town root; cd in one CMD line does not persist to the next.
func rewriteQAMayorRigPrefix(cmd, rig string) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" || commandHasRigPathContext(trimmed, rig) {
		return cmd, false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "export ") && !strings.Contains(lower, "bd ") {
		return cmd, false
	}
	if strings.HasPrefix(lower, "cd ") {
		rest := strings.TrimSpace(trimmed[3:])
		if strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "~") {
			return cmd, false
		}
		restLower := strings.ToLower(rest)
		mayorRig := strings.ToLower(rig + "/mayor/rig")
		if strings.HasPrefix(restLower, mayorRig) {
			return cmd, false
		}
		// Rewrite cd <rig>/<subdir> → cd <subdir> then prepend mayor/rig.
		rigPrefix := strings.ToLower(rig + "/")
		if strings.HasPrefix(restLower, rigPrefix) {
			subdir := rest[len(rigPrefix):]
			andIdx := strings.Index(subdir, " && ")
			if andIdx >= 0 {
				dir := subdir[:andIdx]
				suffix := subdir[andIdx:]
				mayorPath := rigMayorRigPath(rig)
				return "cd " + mayorPath + " && cd " + dir + suffix, true
			}
			mayorPath := rigMayorRigPath(rig)
			return "cd " + mayorPath + " && cd " + subdir, true
		}
		mayorPath := rigMayorRigPath(rig)
		return "cd " + mayorPath + " && " + trimmed, true
	}
	needsPrefix := false
	for _, p := range []string{"cat ", "head ", "tail ", "test ", "find ", "wc ", "ls ", "stat ", "grep ", "bd ", "bd\t"} {
		if strings.HasPrefix(lower, p) {
			needsPrefix = true
			break
		}
	}
	if !needsPrefix {
		return cmd, false
	}
	mayorPath := rigMayorRigPath(rig)
	prefix := "cd " + mayorPath + " && "
	if strings.Contains(lower, "bd ") || strings.Contains(lower, "bd\t") {
		prefix = "export BEADS_DIR=$GT_ROOT/" + rig + "/.beads && " + prefix
	}
	return prefix + trimmed, true
}

// rewriteBdListImplementScope scopes bd list to implement beads and includes in_progress work.
func rewriteBdListImplementScope(cmd, titleContains string) (string, bool) {
	titleContains = strings.TrimSpace(titleContains)
	if titleContains == "" {
		return cmd, false
	}
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "bd list") || strings.Contains(lower, "grep") {
		return cmd, false
	}
	q := "'" + strings.ReplaceAll(titleContains, "'", `'"'"'`) + "'"
	out := strings.TrimSpace(cmd)
	hasStatus := strings.Contains(lower, "--status=open") || strings.Contains(lower, "--status=in_progress") ||
		strings.Contains(lower, "--status=closed") || strings.Contains(lower, "--status open")
	if !hasStatus {
		// Bare `bd list` only shows open issues (often role beads). Show implement beads across statuses.
		openList := injectBdListStatusFlags(out, "open,in_progress")
		closedList := injectBdListStatusFlags(out, "closed")
		script := fmt.Sprintf(
			`(echo '=== open/in_progress implement ==='; ( %s ) | grep -Fi %s || true; echo '=== closed implement ==='; ( %s ) | grep -Fi %s | head -30 || true)`,
			openList, q, closedList, q,
		)
		return script, true
	}
	if strings.Contains(lower, "--status=open") && !strings.Contains(lower, "--status=in_progress") {
		out = strings.Replace(out, "--status=open", "--status=open,in_progress", 1)
		out = strings.Replace(out, "--status open", "--status open,in_progress", 1)
	}
	return out + " | grep -Fi " + q + " || true", true
}

// injectBdListStatusFlags adds --status/--flat/--limit=0 to a bd list command that lacks --status.
func injectBdListStatusFlags(cmd, status string) string {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "--status=") || strings.Contains(lower, "--status ") {
		return cmd
	}
	re := regexp.MustCompile(`(?i)\bbd\s+list\b`)
	return re.ReplaceAllString(cmd, "bd list --status="+status+" --flat --limit=0")
}

// isScopedImplementBdListGrep reports bd list output filtered to implement bead titles.
func isScopedImplementBdListGrep(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "bd list") && strings.Contains(lower, "grep -fi")
}

// isScopedImplementBdListEmpty is true when scoped grep found no matching beads (exit 1).
func isScopedImplementBdListEmpty(cmd string, cmdErr error) bool {
	if cmdErr == nil || !isScopedImplementBdListGrep(cmd) {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(cmdErr, &exitErr) || exitErr.ExitCode() != 1 {
		return false
	}
	return true
}

// isGrepExitCode1 reports whether the command is a grep invocation that exited
// with code 1 (no matches found). This is expected behavior, not a failure.
func isGrepExitCode1(cmd string, cmdErr error) bool {
	if cmdErr == nil {
		return false
	}
	// Only a standalone, non-quiet read/search may treat exit 1 as no matches.
	// A grep anywhere in a test/build/smoke chain says nothing about which step
	// failed, and grep -q itself is an assertion whose failure must stay visible.
	search := strings.TrimSpace(cmd)
	for strings.HasPrefix(search, "cd ") {
		rest := orchestrator.StripFirstShellCDPrefix(search)
		if rest == "" || rest == search {
			return false
		}
		search = rest
	}
	if strings.ContainsAny(search, ";&|<>`$\n\r") {
		return false
	}
	fields := strings.Fields(search)
	if len(fields) < 2 || fields[0] != "grep" {
		return false
	}
	for _, field := range fields[1:] {
		if field == "--" {
			break
		}
		if field == "--quiet" || field == "--silent" || (strings.HasPrefix(field, "-") && !strings.HasPrefix(field, "--") && strings.Contains(field, "q")) {
			return false
		}
	}
	var exitErr *exec.ExitError
	if !errors.As(cmdErr, &exitErr) || exitErr.ExitCode() != 1 {
		return false
	}
	return true
}

// orchestratedWritesGoUnderLayout reports heredoc/redirect commands that write .go under layout_root.
func orchestratedWritesGoUnderLayout(cmd string, v orchestrator.WorkflowValidation) bool {
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	if layout == "" {
		return false
	}
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, ".go") {
		return false
	}
	if !strings.Contains(lower, "<<") && !strings.Contains(lower, "cat >") && !strings.Contains(lower, "cat>>") {
		return false
	}
	return strings.Contains(lower, layout)
}

// rewriteBdListLimit ensures bd list counts are not capped at 50 (beads default).
func rewriteBdListLimit(cmd string) (string, bool) {
	return sanitizeBdListCommand(cmd)
}

// rewriteBdCloseWithAutoCommit appends --dolt-auto-commit=on to bd close commands
// so the close persists immediately (BD_DOLT_AUTO_COMMIT env var is not recognized by bd).
func rewriteBdCloseWithAutoCommit(cmd string) string {
	lower := strings.ToLower(cmd)
	idx := strings.Index(lower, "bd close")
	if idx < 0 {
		return cmd
	}
	// Already has --dolt-auto-commit
	if strings.Contains(lower, "--dolt-auto-commit") {
		return cmd
	}
	// Find the end of the bd close command (next && or end of string)
	rest := cmd[idx:]
	endIdx := strings.Index(rest, "&&")
	var insertPoint int
	if endIdx >= 0 {
		insertPoint = idx + endIdx
	} else {
		insertPoint = len(cmd)
	}
	// Insert --dolt-auto-commit=on before any trailing && or at end
	return cmd[:insertPoint] + " --dolt-auto-commit=on" + cmd[insertPoint:]
}

// rewriteBdStripBeadsDir strips "export BEADS_DIR=... &&" from bd commands.
// It prepends "unset BEADS_DIR &&" ONLY when stripping an explicit export,
// so the polecat's env var (from beads_dir: true) passes through otherwise.
var beadsDirExportRE = regexp.MustCompile(`(?i)\s*(?:export\s+)?BEADS_DIR=(\S+)\s*(?:&&|;)\s*`)

func rewriteBdStripBeadsDir(cmd string) (string, bool) {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "bd ") {
		return cmd, false
	}
	changed := false

	// Check if there's an explicit BEADS_DIR=.../.beads export that we should preserve
	beadsDirMatch := beadsDirExportRE.FindStringSubmatch(cmd)
	preserveBeadsDir := false
	if len(beadsDirMatch) >= 2 {
		beadsDirVal := beadsDirMatch[1]
		if strings.HasSuffix(beadsDirVal, "/.beads") || strings.HasSuffix(beadsDirVal, "/.beads\"") || strings.HasSuffix(beadsDirVal, "/.beads'") {
			preserveBeadsDir = true
		}
	}

	// Strip "export BEADS_DIR=... &&" from the command text
	stripped := beadsDirExportRE.ReplaceAllString(cmd, "")
	if stripped != cmd {
		changed = true
		cmd = stripped
	}

	// Only prepend "unset BEADS_DIR &&" if we actually stripped an explicit export.
	// If there was no explicit export, leave the polecat's env var (from beads_dir: true) alone.
	if !preserveBeadsDir && stripped != cmd {
		if !strings.Contains(strings.ToLower(cmd), "unset beads_dir") {
			cmd = "unset BEADS_DIR && " + cmd
			changed = true
		}
	} else if preserveBeadsDir {
		// Remove any prepended unset if we're preserving
		if strings.Contains(strings.ToLower(cmd), "unset beads_dir") {
			cmd = strings.ReplaceAll(cmd, "unset BEADS_DIR && ", "")
			cmd = strings.ReplaceAll(cmd, "unset BEADS_DIR; ", "")
			changed = true
		}
	}
	return cmd, changed
}

var (
	goSmokeStripPkillRE        = regexp.MustCompile(`(?i)\s*&&\s*pkill\s+-f\s+[^&|;]+`)
	goSmokeStripBuildRE        = regexp.MustCompile(`(?i)go\s+build\s+\./\.\.\.\s*&&\s*`)
	goSmokeStripTidyRE         = regexp.MustCompile(`(?i)go\s+mod\s+tidy\s*&&\s*`)
	goSmokeServerBgRE          = regexp.MustCompile(`(?i)(go\s+run\s+(?:\.\/)?cmd/server[^\s&;]*)\s*&`)
	goSmokeWorkDirRE           = regexp.MustCompile(`(?i)cd\s+([^\s&;]+linkshelf[^\s&;]*)`)
	goSmokeLocalhostRE         = regexp.MustCompile(`(?i)(?:localhost|127\.0\.0\.1):(\d{2,5})`)
	pythonSmokeJobCtrlRE       = regexp.MustCompile(`(?i)\b(kill|wait)\b((?:\s+-[^ \t;|]+)*)\s+%[0-9]+\b`)
	pythonSmokeStripPkillRE    = regexp.MustCompile(`(?i)\s*(?:&&|;|\|\|)\s*pkill\s+-f\s+[^;&|\n]+`)
	pythonSmokeSubshellBgRE    = regexp.MustCompile(`(?s)\(\s*[^()]*?\buvicorn\b[^()]*?\s+&\s*\)`)
	pythonSmokeSubshellInnerRE = regexp.MustCompile(`(?s)\(\s*(.*?)\s+&\s*\)`)
)

// normalizeGoCommandTypos fixes common model mistakes in go subcommands (e.g. "go build./...").
func normalizeGoCommandTypos(cmd string) (string, bool) {
	repls := []struct{ old, new string }{
		{"go build./", "go build ./"},
		{"go build..", "go build ./"},
		{"go test./", "go test ./"},
		{"go run./", "go run ./"},
		{"go vet./", "go vet ./"},
		{"-count=1./", "-count=1 ./"},
		{"-count=1..", "-count=1 ./"},
	}
	changed := false
	for _, r := range repls {
		if strings.Contains(cmd, r.old) {
			cmd = strings.ReplaceAll(cmd, r.old, r.new)
			changed = true
		}
	}
	return cmd, changed
}

// normalizeGoDevServerSmokeCommand fixes polecat-invented server smoke chains (Go or Python).
func normalizeGoDevServerSmokeCommand(cmd, townRoot, rig string, v orchestrator.WorkflowValidation) (string, bool) {
	if !isDevServerSmokeCommand(cmd) {
		return cmd, false
	}
	if orchestrator.RigUsesDockerComposeRuntime(townRoot, rig, v) {
		return cmd, false
	}
	lower := strings.ToLower(cmd)
	if orchestrator.WorkflowUsesPython(v) && strings.Contains(lower, "uvicorn") {
		// Do not splice a second lifecycle into a self-managed smoke check.
		// Appending cleanup can escape its subshell and turn a failed probe (or
		// even a failed cd) into exit 0. Preserve its redirects and exit status.
		if pythonSmokeManagesProcess(cmd) {
			return cmd, false
		}
		if !strings.Contains(lower, "curl") {
			return simplifyDevServerSmoke(cmd, townRoot, rig, v)
		}
		return normalizePythonDevServerSmoke(cmd), true
	}
	if !orchestrator.WorkflowUsesGo(v) {
		return cmd, false
	}
	out := cmd
	changed := false
	if goSmokeStripPkillRE.MatchString(out) {
		out = goSmokeStripPkillRE.ReplaceAllString(out, "")
		changed = true
	}
	if orchestrator.WorkflowUsesGo(v) && goSmokeStripBuildRE.MatchString(out) {
		out = goSmokeStripBuildRE.ReplaceAllString(out, "")
		changed = true
	}
	if orchestrator.WorkflowUsesGo(v) && goSmokeStripTidyRE.MatchString(out) {
		out = goSmokeStripTidyRE.ReplaceAllString(out, "")
		changed = true
	}
	if goRunCmdServerMainRE.MatchString(out) {
		out = goRunCmdServerMainRE.ReplaceAllString(out, "go run ./cmd/server")
		changed = true
	}
	if goRunMainRE.MatchString(out) {
		out = goRunMainRE.ReplaceAllString(out, "go run .")
		changed = true
	}
	if short, ok := simplifyDevServerSmoke(out, townRoot, rig, v); ok {
		return short, true
	}
	if strings.Contains(strings.ToLower(out), "curl ") && !strings.Contains(out, "--max-time") {
		for _, pair := range []struct{ old, new string }{
			{"curl -sf ", "curl -sf --max-time 10 "},
			{"curl -sSf ", "curl -sSf --max-time 10 "},
			{"curl -s ", "curl -s --max-time 10 "},
		} {
			if strings.Contains(out, pair.old) {
				out = strings.ReplaceAll(out, pair.old, pair.new)
				changed = true
			}
		}
	}
	if strings.Contains(out, "sleep 2") {
		out = strings.ReplaceAll(out, "sleep 2", "sleep 4")
		changed = true
	}
	if fixed, ok := ensureGoSmokeShellReturns(out); ok {
		out = fixed
		changed = true
	}
	return strings.TrimSpace(out), changed
}

func pythonSmokeManagesProcess(cmd string) bool {
	if !strings.Contains(cmd, "curl") {
		return false
	}
	for _, match := range regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)=\$!\s*(?:;|&&)`).FindAllStringSubmatch(cmd, -1) {
		pid := regexp.QuoteMeta(match[1])
		// Match cleanup of the captured PID, not an unrelated kill or prose.
		cleanup := regexp.MustCompile(`\bkill\s+(?:--\s+)?"?\$(?:` + pid + `\b|\{` + pid + `\})"?(?:\s|;|$)`)
		if cleanup.MatchString(cmd) {
			return true
		}
	}
	return false
}

func normalizePythonDevServerSmoke(cmd string) string {
	// Strip self-referential `pkill -f "server ..."` cleanup before anything
	// else: the quoted literal would make isUvicornCommand reject the command,
	// and executing it kills the invoking shell (its own cmdline contains the
	// pattern), stranding the backgrounded server until exec timeout.
	cmd = pythonSmokeStripPkillRE.ReplaceAllString(cmd, "")
	cmd = strings.TrimSpace(cmd)
	// Unwrap `(cd dir && uvicorn ... &)` subshells: backgrounding inside a
	// subshell breaks pid capture and leaves unbalanced parens after rewrite.
	cmd = pythonSmokeSubshellBgRE.ReplaceAllStringFunc(cmd, func(m string) string {
		if in := pythonSmokeSubshellInnerRE.FindStringSubmatch(m); in != nil {
			return strings.TrimSpace(in[1]) + " &"
		}
		return m
	})
	for _, bad := range []string{"--stdout", "--no-access-log"} {
		cmd = strings.ReplaceAll(cmd, " "+bad+" ", " ")
		cmd = strings.ReplaceAll(cmd, " "+bad, "")
	}
	// Convert shell job-control references such as `kill %1` / `wait %1` into
	// pid-based shutdowns before rewriting the command.
	cmd = pythonSmokeJobCtrlRE.ReplaceAllString(cmd, `${1}${2} $$_uvpid`)
	cmd = strings.ReplaceAll(cmd, "kill  $$_uvpid", "kill $$_uvpid")
	cmd = strings.ReplaceAll(cmd, "wait  $$_uvpid", "wait $$_uvpid")
	// &> /dev/null is bash-only; replace with POSIX redirect.
	cmd = strings.ReplaceAll(cmd, "&> /dev/null", ">/dev/null 2>&1")
	cmd = strings.ReplaceAll(cmd, "--host 127.0.0.1", "--host 127.0.0.1")
	if !strings.Contains(cmd, "--max-time") {
		for _, pair := range []struct{ old, new string }{
			{"curl -sf ", "curl -sf --max-time 10 "},
			{"curl -sSf ", "curl -sSf --max-time 10 "},
			{"curl -s ", "curl -s --max-time 10 "},
		} {
			if strings.Contains(cmd, pair.old) {
				cmd = strings.ReplaceAll(cmd, pair.old, pair.new)
			}
		}
	}
	// Uvicorn without curl: background + redirect so shell doesn't hang, then kill.
	// Skip if uvicorn appears only in echo/cat/string context (not as a command).
	if strings.Contains(cmd, "uvicorn") && isUvicornCommand(cmd) && !strings.Contains(cmd, "curl") {
		// Replace only standalone & (not &&) with redirect.
		cmd = regexp.MustCompile(`([^&]|^)\s&\s`).ReplaceAllString(cmd, "${1} >/dev/null 2>&1 & ")
		cmd = strings.TrimSpace(cmd) + " _uvpid=$!; sleep 1; kill $_uvpid 2>/dev/null || true; wait $_uvpid 2>/dev/null || true"
	}
	// block and curl has a running server to hit.
	if strings.Contains(cmd, "uvicorn") && isUvicornCommand(cmd) && strings.Contains(cmd, "curl") {
		// Strip any prior broken _uvpid/kill so we can rewrite cleanly.
		cmd = strings.ReplaceAll(cmd, " & _uvpid=$! ", " & ")
		cmd = regexp.MustCompile(`\s*;\s*kill\s+\$?_uvpid\b[^;]*`).ReplaceAllString(cmd, "")
		cmd = regexp.MustCompile(`\s*;\s*wait\s+\$?_uvpid\b[^;]*`).ReplaceAllString(cmd, "")
		// Find the & that backgrounds uvicorn. It may be followed by space, ), ;, or end-of-cmd.
		// Match across newlines because LLM-generated smoke commands often split the shell body.
		bgRE := regexp.MustCompile(`(?ms)\buvicorn\b.*?\s&(?:\s|[);]|$)`)
		if loc := bgRE.FindStringIndex(cmd); loc != nil {
			ampIdx := loc[1] - 1
			for ampIdx > 0 && cmd[ampIdx] != '&' {
				ampIdx--
			}
			rest := strings.TrimSpace(cmd[ampIdx+1:])
			rest = strings.TrimLeft(rest, " );\t&")
			rest = strings.TrimSpace(rest)
			cmd = cmd[:ampIdx] + " >/dev/null 2>&1 & _uvpid=$!"
			if !strings.Contains(strings.ToLower(rest), "sleep ") {
				cmd += "; sleep 2"
			}
			cmd += " && " + rest
			cmd = strings.TrimRight(cmd, " ;&") + " ; kill $_uvpid 2>/dev/null || true; wait $_uvpid 2>/dev/null || true"
		}
	}
	if strings.Contains(cmd, "uvicorn") && strings.Contains(cmd, "kill $_uvpid") && !strings.Contains(cmd, "_uvpid=$!") {
		cmd = strings.ReplaceAll(cmd, " & ", " >/dev/null 2>&1 & _uvpid=$! ")
		cmd = strings.ReplaceAll(cmd, "&\n", ">/dev/null 2>&1 & _uvpid=$!\n")
		cmd = strings.ReplaceAll(cmd, "&\r\n", ">/dev/null 2>&1 & _uvpid=$!\r\n")
		cmd = strings.ReplaceAll(cmd, "&;", ">/dev/null 2>&1 & _uvpid=$!;")
	}
	return cmd
}

// ensureGoSmokeShellReturns appends kill/wait so sh -c does not block until go run exits.
// Without this, `go run ./cmd/server & … && curl …` waits on the background server forever.
func ensureGoSmokeShellReturns(cmd string) (string, bool) {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "go run") || !strings.Contains(lower, "cmd/server") ||
		!strings.Contains(lower, "&") || !strings.Contains(lower, "curl") {
		return cmd, false
	}
	if strings.Contains(lower, "_gtsrv=") {
		return cmd, false
	}
	out := goSmokeServerBgRE.ReplaceAllString(cmd, `${1} & _gtsrv=$!;`)
	if out == cmd {
		return cmd, false
	}
	out = strings.ReplaceAll(out, "_gtsrv=$! sleep", "_gtsrv=$!; sleep")
	out = strings.ReplaceAll(out, "_gtsrv=$! && sleep", "_gtsrv=$!; sleep")
	// Do not wait on go run — first compile can take minutes; kill the wrapper only.
	return strings.TrimSpace(out) + `; kill ${_gtsrv} 2>/dev/null`, true
}

// simplifyGoDevServerSmoke is an alias for tests and legacy call sites.
func simplifyGoDevServerSmoke(cmd, townRoot, rig string, v orchestrator.WorkflowValidation) (string, bool) {
	return simplifyDevServerSmoke(cmd, townRoot, rig, v)
}

// simplifyDevServerSmoke replaces agent server CMDs with doc-derived background server + curl probes.
func simplifyDevServerSmoke(cmd, townRoot, rig string, v orchestrator.WorkflowValidation) (string, bool) {
	if !isDevServerSmokeCommand(cmd) {
		return cmd, false
	}
	if townRoot != "" && rig != "" && !orchestrator.WorkflowNeedsQARuntimeSmoke(townRoot, rig, v) &&
		!orchestrator.WorkflowNeedsRuntimeSmoke(townRoot, rig, v) {
		return cmd, false
	}
	workDir := smokeWorkDirFromCommand(cmd)
	if workDir == "" {
		return cmd, false
	}
	spec, _ := orchestrator.LoadAPISmokeSpecFromRig(townRoot, rig, v)
	if spec.ServerStart == "" {
		if orchestrator.WorkflowUsesPython(v) {
			spec.ServerStart = orchestrator.ExtractPythonServerStartFromText(cmd)
		} else if target := extractGoRunTarget(cmd); target != "" {
			spec.ServerStart = target
		} else if orchestrator.IsFlatGoServerCommand(cmd) {
			spec.ServerStart = "go run ."
		} else {
			spec.ServerStart = "go run ./cmd/server"
		}
	}
	if orchestrator.WorkflowUsesPython(v) && v.UsesPythonVenv() {
		venv := v.PythonVenvRelDir()
		venvBin, err := filepath.Abs(filepath.Join(townRoot, rig, "mayor", "rig", venv, "bin"))
		if err != nil {
			return cmd, false
		}
		for _, prefix := range []string{venv + "/bin/", "./" + venv + "/bin/"} {
			if strings.HasPrefix(spec.ServerStart, prefix) {
				spec.ServerStart = shellQuote(venvBin) + "/" + strings.TrimPrefix(spec.ServerStart, prefix)
				break
			}
		}
		spec.ServerStart = "PATH=" + shellQuote(venvBin) + ":\"$PATH\" " + spec.ServerStart
	}
	built := orchestrator.BuildRuntimeSmokeShell(workDir, spec)
	if built == "" {
		return cmd, false
	}
	return built, true
}

func smokeWorkDirFromCommand(cmd string) string {
	// Join chained cds before go run (cd testgt3/mayor/rig && cd linkshelf → testgt3/mayor/rig/linkshelf).
	var joined string
	for _, p := range strings.Split(cmd, "&&") {
		p = strings.TrimSpace(p)
		lower := strings.ToLower(p)
		if strings.Contains(lower, "go run") || strings.Contains(lower, "uvicorn") ||
			strings.Contains(lower, "gunicorn") || strings.Contains(lower, "flask run") {
			break
		}
		if !strings.HasPrefix(lower, "cd ") {
			continue
		}
		dir := strings.Trim(strings.TrimSpace(p[3:]), `"'`)
		if dir == "" {
			continue
		}
		if joined == "" {
			joined = dir
			continue
		}
		if strings.HasPrefix(dir, "/") || strings.Contains(dir, "mayor/rig") {
			joined = dir
		} else {
			joined = strings.TrimSuffix(joined, "/") + "/" + strings.TrimPrefix(dir, "/")
		}
	}
	if joined != "" {
		return joined
	}
	if m := goSmokeWorkDirRE.FindStringSubmatch(cmd); len(m) >= 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func smokeLocalhostPort(cmd string) int {
	if m := goSmokeLocalhostRE.FindStringSubmatch(cmd); len(m) >= 2 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 && p <= 65535 {
			return p
		}
	}
	return 8080
}

// orchestratedCommandTimeout returns a max runtime for long polecat smoke tests.
func orchestratedCommandTimeout(cmd string) time.Duration {
	lower := strings.ToLower(cmd)
	// Docker compose builds/runs and Playwright E2E suites need generous headroom even when
	// chained with faster commands like pytest or npm install.
	if strings.Contains(lower, "docker compose") || strings.Contains(lower, "docker-compose") {
		return 5 * time.Minute
	}
	if strings.Contains(lower, "playwright") {
		return 5 * time.Minute
	}
	if strings.Contains(lower, "go run") && strings.Contains(lower, "curl") {
		return 3 * time.Minute
	}
	if strings.Contains(lower, "go build ./...") || strings.Contains(lower, "go test ./...") {
		return 5 * time.Minute
	}
	// Python smoke: uvicorn/gunicorn + curl.
	if (strings.Contains(lower, "uvicorn") || strings.Contains(lower, "gunicorn")) &&
		strings.Contains(lower, "curl") {
		return 30 * time.Second
	}
	// Python test suite (bare pytest/unittest without Playwright/Docker).
	if strings.Contains(lower, "pytest") || strings.Contains(lower, "python3 -m unittest") {
		return 2 * time.Minute
	}
	// Bare server start (no curl) — safety cap, shouldn't happen after guards.
	// Go compile can be slow; give it more time.
	if strings.Contains(lower, "go run") && !strings.Contains(lower, "curl") {
		return 2 * time.Minute
	}
	if strings.Contains(lower, "uvicorn") || strings.Contains(lower, "gunicorn") {
		return 15 * time.Second
	}
	// Any other long-running command.
	if strings.Contains(lower, "pip install") || strings.Contains(lower, "go mod") {
		return 2 * time.Minute
	}
	// npm install can be slow; npm run build needs time for large frontends.
	if strings.Contains(lower, "npm install") {
		return 60 * time.Second
	}
	if strings.Contains(lower, "npm run") || strings.Contains(lower, "npx") {
		return 30 * time.Second
	}
	// spec-index calls an LLM to generate the workflow profile — needs generous timeout.
	if strings.Contains(lower, "gt rig spec-index") {
		return 3 * time.Minute
	}
	if strings.Contains(lower, "gt rig sync-planning") {
		return 3 * time.Minute
	}
	return 60 * time.Second
}

func commandTimeoutDur(cmd string, overrideSec int) time.Duration {
	if overrideSec > 0 {
		return time.Duration(overrideSec) * time.Second
	}
	return orchestratedCommandTimeout(cmd)
}

// formatSuccessCommandOutput makes successful runs visible when tools print nothing (e.g. go mod tidy).
func formatSuccessCommandOutput(out []byte) string {
	if strings.TrimSpace(string(out)) != "" {
		return stripPythonVenvNoise(string(out))
	}
	return "(exit 0, no output)\n"
}

// stripPythonVenvNoise removes known venv .pth file errors from compileall output that
// are harmless but confuse LLMs into trying to "fix" the virtual environment.
func stripPythonVenvNoise(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			out = append(out, line)
			continue
		}
		if strings.Contains(trimmed, "__editable__") && strings.Contains(trimmed, ".pth") {
			continue
		}
		if strings.Contains(trimmed, "distutils-precedence.pth") {
			continue
		}
		if strings.Contains(trimmed, "ModuleNotFoundError: No module named '__editable__") {
			continue
		}
		if strings.Contains(trimmed, "AttributeError: module '_distutils_hack' has no attribute 'add_shim'") {
			continue
		}
		if trimmed == "Remainder of file ignored" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// cmdFailureTracker detects repeated failures of the same command (infinite loops).
var (
	cmdFailureMu   sync.Mutex
	cmdFailureHash = map[string]int{} // normalized cmd → consecutive failure count
)

const cmdLoopThreshold = 3

func normalizedCmdKey(cmd string) string {
	s := strings.TrimSpace(cmd)
	s = strings.ReplaceAll(s, "\t", " ")
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	return s
}

func trackCmdFailure(cmd string) int {
	cmdFailureMu.Lock()
	defer cmdFailureMu.Unlock()
	key := normalizedCmdKey(cmd)
	cmdFailureHash[key]++
	return cmdFailureHash[key]
}

func clearCmdFailure(cmd string) {
	cmdFailureMu.Lock()
	defer cmdFailureMu.Unlock()
	delete(cmdFailureHash, normalizedCmdKey(cmd))
}

func runOrchestratedCommand(cmd, workDir, sessionName string, env []string, cmdTimeoutSec int) ([]byte, error) {
	cmdStart := time.Now()
	// Defense in depth: any Node dependency-install command reaching this chokepoint —
	// whether generated by the orchestrator, the LLM, the judge, or a hand-edited
	// profile — gets lifecycle-script hardening. Supply-chain worms (Shai-Hulud and
	// friends) abuse preinstall/postinstall hooks to run credential-stealing payloads
	// during "npm install".
	cmd = orchestrator.HardenNodeInstallCommand(cmd)
	cmd = normalizeGoRunTarget(cmd)
	logCmd := truncateCmdForLog(cmd, 120)
	orchestratedPrintf("[gt-agent] exec start: %s\n", logCmd)

	if sessionName != "" {
		env = append(env, "GT_SESSION="+sessionName)
	}
	if workDir == "" {
		workDir = "."
	}
	dur := commandTimeoutDur(cmd, cmdTimeoutSec)
	orchestratedPrintf("[gt-agent] exec timeout: cmdTimeoutSec=%d dur=%s cmd=%s\n", cmdTimeoutSec, dur, logCmd)

	if !needsOrchestratedScriptFile(cmd) {
		shell, flag := "/bin/sh", "-c"
		if isGoDevServerSmokeCommand(cmd) {
			shell, flag = "/bin/bash", "-c"
			cmd = wrapStrictBashSmoke(cmd)
		}
		c := exec.Command(shell, flag, cmd)
		c.Env = env
		c.Dir = workDir
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		var stdout, stderr bytes.Buffer
		c.Stdout = &stdout
		c.Stderr = &stderr
		if err := c.Start(); err != nil {
			return nil, err
		}
		orchestratedPrintf("[gt-agent] exec pid: %d\n", c.Process.Pid)
		debugLog(fmt.Sprintf("EXEC START pid=%d dur=%s cmd=%s", c.Process.Pid, dur, logCmd))
		auditExecStart(cmd, workDir, sessionName, c.Process.Pid, cmdTimeoutSec)
		timedOut, waitErr := waitWithTimeout(c, dur, logCmd)
		out := append(stdout.Bytes(), stderr.Bytes()...)
		auditExecDone(cmd, workDir, sessionName, c.Process.Pid, timedOut, waitErr, time.Since(cmdStart), out)
		debugLog(fmt.Sprintf("EXEC DONE pid=%d duration=%s timedOut=%v err=%v", c.Process.Pid, time.Since(cmdStart).Round(time.Millisecond), timedOut, waitErr))
		orchestratedPrintf("[gt-agent] exec done: %s pid=%d duration=%s err=%v\n", logCmd, c.Process.Pid, time.Since(cmdStart).Round(time.Millisecond), waitErr)
		if timedOut {
			fails := trackCmdFailure(cmd)
			orchestratedPrintf("[gt-agent] exec loop: cmd=%s consecutive_failures=%d threshold=%d\n", logCmd, fails, cmdLoopThreshold)
			if fails >= cmdLoopThreshold {
				return out, fmt.Errorf("LOOP DETECTED: command '%s' has timed out %d times in a row. Do NOT retry this exact command. The working directory or paths may be wrong — verify the CWD exists and files are at the expected paths before retrying with a different approach.", logCmd, fails)
			}
			return out, fmt.Errorf("command exceeded %s: %s", dur, logCmd)
		}
		clearCmdFailure(cmd)
		return out, waitErr
	}

	script := prepareOrchestratedScript(cmd)
	tmp, err := os.CreateTemp("", "gt-agent-orch-*.sh")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := fmt.Fprintf(tmp, "#!/bin/bash\nset -euo pipefail\n%s\n", script); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Chmod(0700); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}

	c := exec.Command("/bin/bash", tmpPath)
	c.Env = env
	c.Dir = workDir
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		return nil, err
	}
	orchestratedPrintf("[gt-agent] exec pid (script): %d\n", c.Process.Pid)
	debugLog(fmt.Sprintf("EXEC START (script) pid=%d dur=%s cmd=%s", c.Process.Pid, dur, logCmd))
	auditExecStart(cmd, workDir, sessionName, c.Process.Pid, cmdTimeoutSec)
	timedOut, waitErr := waitWithTimeout(c, dur, logCmd)
	out := append(stdout.Bytes(), stderr.Bytes()...)
	auditExecDone(cmd, workDir, sessionName, c.Process.Pid, timedOut, waitErr, time.Since(cmdStart), out)
	debugLog(fmt.Sprintf("EXEC DONE (script) pid=%d duration=%s timedOut=%v err=%v", c.Process.Pid, time.Since(cmdStart).Round(time.Millisecond), timedOut, waitErr))
	orchestratedPrintf("[gt-agent] exec done (script): %s pid=%d duration=%s err=%v\n", logCmd, c.Process.Pid, time.Since(cmdStart).Round(time.Millisecond), waitErr)
	if timedOut {
		fails := trackCmdFailure(cmd)
		orchestratedPrintf("[gt-agent] exec loop: cmd=%s consecutive_failures=%d threshold=%d\n", logCmd, fails, cmdLoopThreshold)
		if fails >= cmdLoopThreshold {
			return out, fmt.Errorf("LOOP DETECTED: command '%s' has timed out %d times in a row. Do NOT retry this exact command. The working directory or paths may be wrong — verify the CWD exists and files are at the expected paths before retrying with a different approach.", logCmd, fails)
		}
		return out, fmt.Errorf("command exceeded %s: %s", dur, logCmd)
	}
	clearCmdFailure(cmd)
	return out, waitErr
}

// waitWithTimeout waits for the command to finish, killing the entire process
// group if it exceeds dur. Returns (timedOut, waitErr). The command runs with
// Setpgid, so c.Process.Pid is the process-group leader; kill(-pid) terminates
// the shell and all descendants. Killing only the parent would leave orphaned
// children (e.g. "go run main.go &" smoke servers) holding the output pipe
// open, so c.Wait() blocks forever and the QA/polecat run hangs.
func waitWithTimeout(c *exec.Cmd, dur time.Duration, logCmd string) (bool, error) {
	// Bound pipe draining after the shell exits. A surviving go-run child can
	// inherit stdout even after its launcher was killed by an EXIT trap.
	c.WaitDelay = 2 * time.Second
	finish := func(waitErr error) error {
		if waitErr != nil {
			// The shell is already reaped. Target only its process group;
			// never fall back to a PID/tree kill after that PID may be reused.
			if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				debugLog(fmt.Sprintf("post-exit group cleanup pid=%d: %v", c.Process.Pid, err))
			}
			if errors.Is(waitErr, exec.ErrWaitDelay) && c.ProcessState != nil && c.ProcessState.Success() {
				orchestratedPrintf("[gt-agent] cleaned background children holding output after successful command exit\n")
				return nil
			}
		}
		return waitErr
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- c.Wait() }()
	if dur <= 0 {
		return false, finish(<-waitCh)
	}

	select {
	case waitErr := <-waitCh:
		return false, finish(waitErr)
	case <-time.After(dur):
		debugLog(fmt.Sprintf("TIMEOUT FIRED pid=%d cmd=%s", c.Process.Pid, logCmd))
		killCommandProcessGroup(c.Process.Pid)
		// Wait for the group to die. If Wait still hasn't returned after a
		// grace period, escalate to a full /proc tree kill.
		select {
		case waitErr := <-waitCh:
			return true, waitErr
		case <-time.After(5 * time.Second):
			debugLog(fmt.Sprintf("GROUP KILL STUCK pid=%d cmd=%s — escalating to /proc tree kill", c.Process.Pid, logCmd))
			killProcessTree(c.Process.Pid)
			return true, <-waitCh
		}
	}
}

// killCommandProcessGroup sends SIGKILL to the process group led by pid. With
// Setpgid the child is the group leader, so kill(-pid) reaches the shell and all
// descendants. Falls back to a /proc walk on failure.
func killCommandProcessGroup(pid int) {
	debugLog(fmt.Sprintf("KILL GROUP pid=%d", pid))
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		debugLog(fmt.Sprintf("KILL GROUP pid=%d failed: %v", pid, err))
		killProcessTree(pid)
	}
}

// debugLog writes directly to a file, bypassing script/pipe buffering.
func debugLog(msg string) {
	f, err := os.OpenFile("/tmp/gt-agent-debug.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("15:04:05.000"), msg)
}

// killProcessTree kills a process and all its children by reading /proc.
func killProcessTree(pid int) {
	debugLog(fmt.Sprintf("KILL TREE pid=%d", pid))
	children := childPids(pid)
	for _, cpid := range children {
		debugLog(fmt.Sprintf("KILL CHILD pid=%d", cpid))
		syscall.Kill(cpid, syscall.SIGKILL)
	}
	debugLog(fmt.Sprintf("KILL PARENT pid=%d", pid))
	syscall.Kill(pid, syscall.SIGKILL)
}

// childPids returns the direct child PIDs of a process by reading /proc.
func childPids(pid int) []int {
	var pids []int
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return pids
	}
	for _, e := range entries {
		if e.Type()&os.ModeDir == 0 {
			continue
		}
		var p int
		if _, err := fmt.Sscanf(e.Name(), "%d", &p); err != nil {
			continue
		}
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p))
		if err != nil {
			continue
		}
		fields := strings.Fields(string(data))
		if len(fields) >= 4 {
			var ppid int
			if _, err := fmt.Sscanf(fields[3], "%d", &ppid); err == nil && ppid == pid {
				pids = append(pids, p)
			}
		}
	}
	return pids
}

// adjustPytestPathsAfterLayoutStrip prepends the layout root to paths in pytest
// commands when a cd into the layout subdirectory was stripped and the working
// directory is now mayor/rig instead of mayor/rig/<layout>.
// E.g. "pytest -v backend/tests/test_main.py" → "pytest -v layout/backend/tests/test_main.py"
func adjustPytestPathsAfterLayoutStrip(cmd, layout, layoutDir string) string {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "pytest") || layout == "" || layout == "." {
		return cmd
	}
	// Find the "pytest" token and only adjust arguments after it
	parts := strings.Fields(cmd)
	pytestIdx := -1
	for i, p := range parts {
		if strings.ToLower(p) == "pytest" {
			pytestIdx = i
			break
		}
	}
	if pytestIdx < 0 {
		return cmd
	}
	layoutPrefix := layout + "/"
	changed := false
	skipNext := false
	for i := pytestIdx + 1; i < len(parts); i++ {
		tok := parts[i]
		if skipNext {
			skipNext = false
			continue
		}
		if pytestOptionTakesValue(tok) {
			skipNext = true
			continue
		}
		// Skip flags, flag values, and already-prefixed paths
		if strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
			continue
		}
		if strings.HasPrefix(tok, layoutPrefix) || strings.HasPrefix(tok, "/") {
			continue
		}
		// Pytest accepts bare directory selectors such as "tests", which do
		// not look like paths by suffix alone.
		if hasRelPathSuffix(tok) || existingRelativePath(layoutDir, tok) {
			parts[i] = layoutPrefix + tok
			changed = true
		}
	}
	if !changed {
		return cmd
	}
	return strings.Join(parts, " ")
}

func pytestOptionTakesValue(option string) bool {
	switch option {
	case "-k", "-m", "-c", "-o", "--confcutdir", "--ignore", "--ignore-glob",
		"--rootdir", "--import-mode", "--deselect", "--basetemp", "--junitxml",
		"--override-ini", "--maxfail", "--tb", "--capture", "--durations",
		"--log-file":
		return true
	default:
		return false
	}
}

func existingRelativePath(root, path string) bool {
	path = strings.Trim(path, "\"'")
	if root == "" || path == "" || filepath.IsAbs(path) {
		return false
	}
	candidate := filepath.Clean(filepath.FromSlash(path))
	if candidate == ".." || strings.HasPrefix(candidate, ".."+string(filepath.Separator)) {
		return false
	}
	_, err := os.Stat(filepath.Join(root, candidate))
	return err == nil
}

// hasRelPathSuffix reports whether a token looks like a relative file path
// (ends with .py, contains / or looks like a directory).
func hasRelPathSuffix(tok string) bool {
	tok = strings.Trim(tok, "\"'")
	if strings.HasSuffix(tok, ".py") || strings.HasSuffix(tok, ".go") {
		return true
	}
	if strings.Contains(tok, "/") || strings.Contains(tok, "\\") {
		return true
	}
	return false
}

// orchestratedCommandWorkDir is the subprocess cwd for rig workflow shell commands.
// All rig-flow prompts tell agents to work from town root with paths like {{rig}}/mayor/rig/....
// Using mayor/rig as cwd makes those paths resolve into a nested {{rig}}/mayor/rig/ subtree.
func orchestratedCommandWorkDir(townRoot, rig, taskState string) string {
	_ = taskState
	if rig == "" || townRoot == "" {
		return townRoot
	}
	return townRoot
}

// composeE2EFileFromCmd extracts the docker-compose file path from a compose E2E command.
// Returns (composeFileRelativeToLayout, found).
func composeE2EFileFromCmd(cmd string) (string, bool) {
	// Look for docker compose up --exit-code-from playwright
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "--exit-code-from playwright") {
		return "", false
	}
	// Extract -f <file> pattern
	re := regexp.MustCompile(`-f\s+([^\s&;]+)`)
	m := re.FindStringSubmatch(cmd)
	if len(m) >= 2 {
		return m[1], true
	}
	// Fallback: default compose file at layout root
	return "docker-compose.yml", true
}

// isHostRunCompose checks if a docker-compose file is a host-run template
// (reaches host via host.docker.internal / network_mode: host, no app service).
func isHostRunCompose(content string) bool {
	lower := strings.ToLower(content)
	// Host-run template markers: reaches host via host.docker.internal or network_mode: host
	if strings.Contains(lower, "host.docker.internal") {
		return true
	}
	if strings.Contains(lower, "network_mode: host") {
		return true
	}
	// Single-container/multi-service templates use internal service networking (app service, etc.)
	// They don't have host.docker.internal or network_mode: host
	return false
}

// maybeWrapHostRunComposeE2E wraps a host-run compose E2E command with host server start/stop.
// Returns wrapped command if it was a host-run compose E2E, otherwise returns original.
func maybeWrapHostRunComposeE2E(cmd, townRoot, rig string, v orchestrator.WorkflowValidation) (string, bool) {
	lower := strings.ToLower(cmd)
	// Only wrap compose E2E commands targeting playwright
	if !strings.Contains(lower, "--exit-code-from playwright") {
		return cmd, false
	}
	if !strings.Contains(lower, "docker compose") && !strings.Contains(lower, "docker-compose") {
		return cmd, false
	}

	// Extract compose file from command
	composeFileRel, ok := composeE2EFileFromCmd(cmd)
	if !ok || composeFileRel == "" {
		return cmd, false
	}

	// Resolve absolute path to the compose file
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	if layout == "" || layout == "." {
		layout = "."
	}
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	if layout != "." {
		rigDir = filepath.Join(rigDir, layout)
	}
	composePath := filepath.Join(rigDir, composeFileRel)

	// Read the compose file to check if it's a host-run template
	content, err := os.ReadFile(composePath)
	if err != nil {
		return cmd, false // file doesn't exist or can't read, don't wrap
	}

	if !isHostRunCompose(string(content)) {
		return cmd, false // not a host-run compose, don't wrap
	}

	// Only wrap if this rig needs QA runtime smoke (has a dev server to start)
	if !orchestrator.WorkflowNeedsQARuntimeSmoke(townRoot, rig, v) {
		return cmd, false
	}

	// Get the dev server start command for this rig
	layoutDir := layout
	if layout == "." {
		layoutDir = ""
	}
	serverStart := orchestrator.DevServerCommand(layoutDir, v)
	if serverStart == "" {
		return cmd, false // no server start command, can't wrap
	}

	// Build the wrapped command with server start + wait + compose + cleanup
	// Pattern similar to BuildRuntimeSmokeShell but with compose instead of curls.
	// Derive the smoke port from the rig's SPEC/architecture/plan docs — the same
	// ground truth the QA command validator (validateQARuntimeSmokeCommand) uses.
	// v.DevServerPort is inferred from SPEC alone (often 8080 for Go) and can
	// disagree with the port the app actually documents/listens on (e.g. 8000),
	// which would make the validator reject our own wrapper (port mismatch) and
	// the readiness curl would never succeed.
	port := v.DevServerPort
	if smokeSpec, err := orchestrator.LoadAPISmokeSpecFromRig(townRoot, rig, v); err == nil && smokeSpec.Port > 0 {
		port = smokeSpec.Port
	}
	if port <= 0 {
		port = 8080
	}

	// Extract the compose command part, stripping any leading `cd ... && `
	// chain that navigates to the rig or layout root. The wrapper already cds
	// into the compose file's directory before starting the server, so leaving
	// the LLM's `cd <rig>/mayor/rig && cd <layout> && docker compose …`
	// prefix in place would try to re-enter a rig dir from inside the layout
	// root (cd fails, E2E never runs).
	composeCmd := cmd
	for {
		t := strings.TrimSpace(composeCmd)
		if !strings.HasPrefix(t, "cd ") {
			break
		}
		rest := t[len("cd "):]
		i := strings.Index(rest, " && ")
		if i < 0 {
			break
		}
		target := strings.Trim(strings.TrimSpace(rest[:i]), `"'`)
		if !couldBeRigOrLayoutCd(target, rig, layout) {
			break
		}
		composeCmd = rest[i+len(" && "):]
	}

	// Build server start + readiness wait + compose + cleanup
	// Use .gt-e2e.pid pattern similar to BuildRuntimeSmokeShell
	var parts []string
	// The server and compose file live in the compose file's DIRECTORY, not the
	// compose file itself — `cd '<compose file>'` always fails with "Not a
	// directory". cd into the containing dir; no-op for a layout-root file.
	if dir := strings.TrimSpace(filepath.Dir(filepath.FromSlash(composeFileRel))); dir != "" && dir != "." {
		parts = append(parts, "cd "+bashSingleQuote(filepath.ToSlash(dir)))
	}
	parts = append(parts, "rm -f .gt-e2e.pid .gt-e2e.log")
	parts = append(parts, "("+serverStart+" >.gt-e2e.log 2>&1 & echo $! >.gt-e2e.pid)")
	// Wait for server to be ready
	parts = append(parts, fmt.Sprintf(`_gtok=0; for _i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30 31 32 33 34 35 36 37 38 39 40; do curl -s --connect-timeout 1 --max-time 2 http://127.0.0.1:%d/ >/dev/null && _gtok=1 && break; sleep 1; done`, port))
	parts = append(parts, `test "$_gtok" = 1`)
	parts = append(parts, composeCmd)
	parts = append(parts, `rc=$?`)
	// Kill the server AND its children: `go run ./cmd/server` spawns the compiled
	// binary as a child, so killing only $! leaves the server holding the port
	// and leaks across QA attempts.
	parts = append(parts, `(_gtsrv=$(cat .gt-e2e.pid 2>/dev/null); [ -n "$_gtsrv" ] && pkill -TERM -P "$_gtsrv" 2>/dev/null || true; kill "$_gtsrv" 2>/dev/null || true; rm -f .gt-e2e.pid .gt-e2e.log)`)
	parts = append(parts, `exit $rc`)

	wrapped := "set -euo pipefail; " + strings.Join(parts, " && ")
	return wrapped, true
}

// couldBeRigOrLayoutCd reports whether a `cd <target>` argument navigates to the
// rig mayor/rig directory or the SPEC layout root — i.e. a cd that the wrapped
// command supersedes after it cds into the compose file's own directory.
func couldBeRigOrLayoutCd(target, rig, layout string) bool {
	target = filepath.ToSlash(strings.TrimSpace(strings.Trim(target, `"'`)))
	if target == "" {
		return false
	}
	layout = strings.Trim(strings.TrimSpace(layout), "/")
	if target == layout && layout != "" && layout != "." {
		return true
	}
	if strings.HasSuffix(target, "/mayor/rig") {
		return true
	}
	if layout != "" && layout != "." && strings.HasSuffix(target, "/"+layout) {
		return true
	}
	return target == filepath.ToSlash(rig+"/mayor/rig")
}

func bashSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
