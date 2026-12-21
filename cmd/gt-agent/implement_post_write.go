package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

// scrubGoFileAfterNativeWrite removes edit/merge conflict markers from .go files after write.
func (r *stateRunner) scrubGoFileAfterNativeWrite(relPath string, combined *strings.Builder) {
	if !strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") {
		return
	}
	if !orchestrator.WorkflowUsesGo(r.v) {
		return
	}
	relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
	if relPath == "" {
		return
	}
	if !strings.HasSuffix(relPath, ".go") && !strings.HasSuffix(relPath, "/go.mod") && relPath != "go.mod" {
		return
	}
	mayorDir := rigMayorRigDir(r.townRoot, r.rig)
	absPath := orchestrator.ResolveRequiredFileOnDisk(mayorDir, relPath, r.v.LayoutRoot)
	changed, n, err := orchestrator.ScrubFileConflictMarkers(absPath)
	if err != nil {
		orchestratedPrintf("[gt-agent] scrub %s: %v\n", relPath, err)
		combined.WriteString(fmt.Sprintf("Failed to scrub %s: %v\n\n", relPath, err))
		return
	}
	if changed {
		orchestratedPrintf("[gt-agent] scrubbed %d conflict marker line(s) from %s\n", n, relPath)
		combined.WriteString(fmt.Sprintf("Scrubbed %d conflict marker line(s) from %s\n\n", n, relPath))
	}
}

// tidyGoFileAfterNativeWrite runs goimports on relPath when available (fixes unused imports after partial EDITs).
func (r *stateRunner) tidyGoFileAfterNativeWrite(relPath string, combined *strings.Builder) {
	if !strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") {
		return
	}
	if !orchestrator.WorkflowUsesGo(r.v) {
		return
	}
	relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
	if relPath == "" || !strings.HasSuffix(relPath, ".go") {
		return
	}
	mayorDir := rigMayorRigDir(r.townRoot, r.rig)
	ran, err := orchestrator.RunGoimportsOnFile(mayorDir, relPath)
	if !ran {
		return
	}
	if err != nil {
		combined.WriteString(fmt.Sprintf("goimports %s: %v\n\n", relPath, err))
		return
	}
	orchestratedPrintf("[gt-agent] goimports -w %s\n", relPath)
	combined.WriteString(fmt.Sprintf("Ran goimports on %s (unused imports / formatting)\n\n", relPath))
}

// runPostNativeWriteVerify runs compile/test for the edited package immediately after WRITE/EDIT.
func (r *stateRunner) runPostNativeWriteVerify(relPath string, sessionName string, cmdEnv []string, combined *strings.Builder) {
	if !strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") {
		return
	}
	relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
	if relPath == "" {
		return
	}
	mayorDir := rigMayorRigDir(r.townRoot, r.rig)

	if orchestrator.WorkflowUsesGo(r.v) {
		if !strings.HasSuffix(relPath, ".go") {
			return
		}
		if err := orchestrator.ValidateHTTPHandlerBeadPrerequisites(mayorDir, relPath, r.v); err != nil {
			r.track.hadCmdFailure = true
			r.track.verifyOK = false
			combined.WriteString(err.Error() + "\n\n")
			orchestratedFprintfStderr("[gt-agent] %s\n", err)
			return
		}
		verifyCmd := orchestrator.GoCompileVerifyCommandForBead(r.v, mayorDir, relPath)
		if verifyCmd == "" {
			return
		}
		if fixed, ok := rewriteUnittestToWorkdirAtTownRoot(verifyCmd, r.rig, r.townRoot, r.v); ok {
			verifyCmd = fixed
		}
		workDir := r.workDir()
		orchestratedPrintf("[gt-agent] post-write verify: %s\n", verifyCmd)
		out, err := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
		outStr := string(out)
		if err != nil && orchestrator.GoCompileOutputHasUnusedImport(outStr) {
			if r.tryGoimportsForCompileFailure(mayorDir, outStr, combined) {
				orchestratedPrintf("[gt-agent] retrying verify after goimports package tidy\n")
				out, err = r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
				outStr = string(out)
			}
		}
		if err != nil && r.tryHandlerWebScaffoldAutoFix(mayorDir, outStr, combined) {
			orchestratedPrintf("[gt-agent] retrying verify after handler web scaffold auto-fix\n")
			out, err = r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
			outStr = string(out)
		}
		if err != nil && r.tryHandlerWebCwdAutoFix(mayorDir, outStr, combined) {
			orchestratedPrintf("[gt-agent] retrying verify after handler web cwd auto-fix\n")
			out, err = r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
			outStr = string(out)
		}
		if err != nil && r.tryHandlerTestStoreDBAutoFix(mayorDir, outStr, combined) {
			orchestratedPrintf("[gt-agent] retrying verify after handler TestMain store.DB auto-fix\n")
			out, err = r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
			outStr = string(out)
		}
		if err != nil || orchestrator.GoToolOutputMatchedNoPackages(outStr) {
			if err == nil {
				err = fmt.Errorf("go matched no packages (no .go sources in target path)")
			}
			r.track.hadCmdFailure = true
			r.track.verifyOK = false
			combined.WriteString(fmt.Sprintf("Post-write verify: %s\nError: %v\nOutput: %s\n\n", verifyCmd, err, outStr))
			if r.hooks.AppendGoCompileContext {
				appendGoCompileSourceContext(combined, r.townRoot, r.rig, mayorDir, r.v.LayoutRoot,
					relPath, r.v, verifyCmd, outStr)
				r.noteImplementationVerifyFailure(verifyCmd, outStr)
			}
			return
		}
		combined.WriteString(fmt.Sprintf("Post-write verify: %s\n%s", verifyCmd, formatSuccessCommandOutput(out)))
		r.cacheValidatedContent(relPath)
		r.track.hadCmdFailure = false
		if r.implementBeadCloseArtifactsReady() {
			r.track.verifyOK = true
			r.persistImplementationProgress(verifyCmd)
			orchestratedPrintf("[gt-agent] post-write verify OK for %s\n", relPath)
			if nudge := r.formatImplementBeadCloseNudge(); nudge != "" {
				combined.WriteString(nudge)
			}
		} else {
			r.track.verifyOK = false
			if testPath := orchestrator.CorrelatedTestPathForSource(r.activeImplementBeadPath(), r.v); testPath != "" {
				combined.WriteString(fmt.Sprintf("\nPackage verify passed. Add **WRITE:** `%s`, re-run Verify, then `bd close`.\n\n", testPath))
			}
		}
		return
	}

	if orchestrator.WorkflowUsesPython(r.v) {
		if !strings.HasSuffix(relPath, ".py") {
			return
		}
		workDir := mayorDir
		if workDir == "" {
			workDir = r.workDir()
		}
		verifyCmd := orchestrator.PythonImplementationVerifyCommandForBead(r.v, mayorDir, relPath)
		if verifyCmd == "" {
			r.cacheValidatedContent(relPath)
			return
		}
		orchestratedPrintf("[gt-agent] post-write verify: %s\n", verifyCmd)
		out, err := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
		outStr := string(out)
		if err != nil {
			// If verify fails due to missing Python deps, attempt auto-install and retry once.
			if pythonVerifyOutputSuggestsMissingDeps(outStr) {
				orchestratedPrintf("[gt-agent] post-write verify missing deps — auto-installing\n")
				retryOut, retryErr := r.autoInstallDepsAndRetry(verifyCmd, workDir, sessionName, cmdEnv, combined)
				if retryErr == nil {
					out = retryOut
					err = nil
					outStr = string(out)
				}
			}
		}
		if err != nil {
			r.track.hadCmdFailure = true
			r.track.verifyOK = false
			combined.WriteString(fmt.Sprintf("Post-write verify: %s\nError: %v\nOutput: %s\n\n", verifyCmd, err, outStr))
			return
		}
		combined.WriteString(fmt.Sprintf("Post-write verify: %s\n%s", verifyCmd, formatSuccessCommandOutput(out)))
		r.cacheValidatedContent(relPath)
		r.track.hadCmdFailure = false
		orchestratedPrintf("[gt-agent] post-write verify OK for %s\n", relPath)
		if r.implementBeadCloseArtifactsReady() {
			r.track.verifyOK = true
			r.persistImplementationProgress(verifyCmd)
			if nudge := r.formatImplementBeadCloseNudge(); nudge != "" {
				combined.WriteString(nudge)
			}
		} else {
			r.track.verifyOK = false
		}
		return
	}
}

// runPostNativeWriteFrontendVerify validates frontend implement files after native WRITE/EDIT.
func (r *stateRunner) runPostNativeWriteFrontendVerify(relPath string, combined *strings.Builder) {
	if !strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") {
		return
	}
	relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
	if relPath == "" || !orchestrator.IsFrontendImplementPath(relPath) {
		return
	}
	mayorDir := rigMayorRigDir(r.townRoot, r.rig)
	if err := orchestrator.ValidateBeadArtifactOnDisk(mayorDir, relPath, r.v); err != nil {
		r.track.hadCmdFailure = true
		r.track.verifyOK = false
		combined.WriteString(fmt.Sprintf("Frontend artifact check failed after %s: %v\n\n", relPath, err))
		orchestratedFprintfStderr("[gt-agent] frontend verify %s: %v\n", relPath, err)
		return
	}
	r.track.verifyOK = true
	r.track.hadCmdFailure = false
	r.cacheValidatedContent(relPath)
	r.persistImplementationProgress("")
	combined.WriteString(fmt.Sprintf("Frontend artifact OK: %s (ready for bd close after queue order)\n\n", relPath))
	orchestratedPrintf("[gt-agent] post-write frontend artifact OK: %s\n", relPath)
}

// runPostNativeWriteDockerVerify validates Docker artifacts against architecture and caches them.
func (r *stateRunner) runPostNativeWriteDockerVerify(relPath string, combined *strings.Builder) {
	if !strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") {
		return
	}
	relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
	if relPath == "" {
		return
	}
	if !orchestrator.WorkflowUsesDocker(r.v) {
		return
	}
	lower := strings.ToLower(relPath)
	mayorDir := rigMayorRigDir(r.townRoot, r.rig)

	if strings.HasSuffix(lower, "dockerfile") {
		abs := filepath.Join(mayorDir, filepath.FromSlash(relPath))
		content, err := os.ReadFile(abs)
		if err != nil {
			return
		}
		archDoc := ""
		if data, err := os.ReadFile(filepath.Join(mayorDir, "architecture.md")); err == nil {
			archDoc = string(data)
		}
		if err := orchestrator.ValidateDockerfileAgainstArchitecture(string(content), archDoc, relPath); err != nil {
			combined.WriteString(fmt.Sprintf("Dockerfile architecture check failed after %s: %v\n\n", relPath, err))
			orchestratedFprintfStderr("[gt-agent] Dockerfile architecture check %s: %v\n", relPath, err)
			return
		}
		r.cacheValidatedContent(relPath)
		combined.WriteString(fmt.Sprintf("Dockerfile OK: %s (matches architecture.md)\n\n", relPath))
		orchestratedPrintf("[gt-agent] post-write Dockerfile OK: %s\n", relPath)
		return
	}

	if strings.Contains(lower, "docker-compose") || strings.HasSuffix(lower, ".env.example") || strings.HasSuffix(lower, ".env") {
		// docker-compose*.yml and env files are cached after successful write.
		r.cacheValidatedContent(relPath)
		combined.WriteString(fmt.Sprintf("Docker artifact OK: %s (cached)\n\n", relPath))
		orchestratedPrintf("[gt-agent] post-write docker artifact cached: %s\n", relPath)
	}
}

// runPostWriteHTTPContract validates cross-file HTTP routing after handler/web writes (GT-VERIFY-007).
func (r *stateRunner) runPostWriteHTTPContract(relPath string, combined *strings.Builder) {
	if !strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") {
		return
	}
	relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
	if !orchestrator.IsHTTPContractRelevantPath(relPath) {
		return
	}
	blocking, warnings, err := orchestrator.ValidateHTTPContractSplit(r.townRoot, r.rig, r.v)
	if err != nil {
		orchestratedFprintfStderr("[gt-agent] HTTP contract check: %v\n", err)
		return
	}
	for _, w := range warnings {
		combined.WriteString(fmt.Sprintf("HTTP contract note (non-blocking): %s\n", w))
		orchestratedPrintf("[gt-agent] HTTP contract note: %s\n", w)
	}
	if len(blocking) == 0 {
		return
	}
	r.track.hadCmdFailure = true
	r.track.verifyOK = false
	msg := fmt.Sprintf("HTTP contract check failed after %s: %s\nReconcile handlers.go with web/index.html per architecture.md before bd close.\n\n", relPath, strings.Join(blocking, "; "))
	combined.WriteString(msg)
	orchestratedFprintfStderr("[gt-agent] %s", msg)
	errStr := strings.Join(blocking, "; ")
	if strings.Contains(errStr, "RequestURI") || strings.Contains(errStr, "ServeMux") {
		if hint := orchestrator.FormatHandlerTraversalRedirectHint(r.townRoot, r.rig, relPath, r.v); hint != "" {
			combined.WriteString(hint + "\n\n")
		}
	}
}

// runPostNativeWriteMainImportCheck verifies cmd/server/main.go imports required
// database drivers from SPEC.md (e.g. _ "github.com/mattn/go-sqlite3").
func (r *stateRunner) runPostNativeWriteMainImportCheck(relPath string, combined *strings.Builder) {
	if !strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") || !orchestrator.WorkflowUsesGo(r.v) {
		return
	}
	relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
	if !orchestrator.IsCmdMainImplementPath(relPath) {
		return
	}
	mayorDir := rigMayorRigDir(r.townRoot, r.rig)
	missing, err := orchestrator.CheckMainMissingDriverImports(mayorDir, relPath, r.v)
	if err != nil {
		r.track.hadCmdFailure = true
		r.track.verifyOK = false
		combined.WriteString(fmt.Sprintf("Missing driver import in %s: %v\n\n", relPath, err))
		return
	}
	if len(missing) > 0 {
		r.track.hadCmdFailure = true
		r.track.verifyOK = false
		combined.WriteString(fmt.Sprintf("Missing driver import(s) in %s: %s\nAdd blank imports (e.g. _ \"%s\") before bd close.\n\n",
			relPath, strings.Join(missing, ", "), missing[0]))
	}
}
