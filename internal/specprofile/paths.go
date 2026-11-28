package specprofile

import (
	"path/filepath"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

// GastownMetaDir is the hidden directory under mayor/rig for machine-local metadata.
const GastownMetaDir = ".gastown"

// WorkflowProfileFilename is the JSON file produced by spec-index / LLM extraction.
const WorkflowProfileFilename = "workflow-profile.json"

// ProfilePath returns the path to workflow-profile.json for a rig.
func ProfilePath(townRoot, rig string) string {
	return filepath.Join(townRoot, rig, "mayor", "rig", GastownMetaDir, WorkflowProfileFilename)
}

// SpecPath returns the canonical SPEC.md path for a rig worktree (falling back to docs/spec.md if present).
func SpecPath(townRoot, rig string) string {
	dir := rigRoot(townRoot, rig)
	if rel := orchestrator.FindRigSpecRootPath(dir); rel != "" {
		return filepath.Join(dir, filepath.FromSlash(rel))
	}
	return filepath.Join(dir, "SPEC.md")
}

// RequirementsPath returns the canonical REQUIREMENTS.md path for a rig worktree.
func RequirementsPath(townRoot, rig string) string {
	return filepath.Join(townRoot, rig, "mayor", "rig", "REQUIREMENTS.md")
}

// rigRoot returns the rig's mayor/rig directory.
func rigRoot(townRoot, rig string) string {
	return filepath.Join(townRoot, rig, "mayor", "rig")
}
