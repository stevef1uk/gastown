package specprofile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

// ProfileFile is the on-disk JSON format (includes provenance).
type ProfileFile struct {
	Version     int                            `json:"version"`
	GeneratedAt string                         `json:"generated_at"`
	Source      string                         `json:"source"`
	Confidence  string                         `json:"confidence"`
	Validation  orchestrator.WorkflowValidation `json:"validation"`
}

// IndexRig reads SPEC.md and writes workflow-profile.json.
// First tries deterministic SPEC parser (no LLM hallucinations).
// Falls back to LLM extraction only when SPEC lacks a parseable layout tree.
func IndexRig(ctx context.Context, townRoot, rig string, force bool) (*ProfileFile, error) {
	// Try deterministic indexer first (uses SPEC layout tree, no LLM)
	if f, err := DeterministicIndexRig(ctx, townRoot, rig); err == nil {
		return f, nil
	} else if errors.Is(err, errDeclaredPhaseAssignment) {
		// Retrying extraction must not silently substitute a smaller workflow
		// after a declared delivery contract failed assignment validation.
		return nil, err
	}

	// Fall back to LLM extraction
	return indexRigLLM(ctx, townRoot, rig, force)
}

// indexRigLLM is the original LLM-based extraction + JUDGE pipeline.
func indexRigLLM(ctx context.Context, townRoot, rig string, force bool) (*ProfileFile, error) {
	bundle, err := orchestrator.LoadSpecBundle(rigRoot(townRoot, rig))
	if err != nil {
		return nil, err
	}
	specText := bundle.CombinedText()
	specFiles := bundle.RelPaths()
	if bundle.IsMultiDoc() {
		log.Printf("[index] rig=%s loaded multi-doc spec bundle: %d files (%d bytes)", rig, len(specFiles), bundle.TotalBytes())
	}

	endpoint, model := ResolveLLMForSpecIndex(townRoot)
	validatorEndpoint, validatorModel := ResolveValidatorLLMForSpecIndex(townRoot)
	v, confidence, err := indexSpecContent(ctx, endpoint, model, specText)
	if err != nil {
		return nil, err
	}
	v.SpecFiles = specFiles

	// Step 1: Write the profile through ClampProfileValidation first, so the
	// phase structure is stabilized (Docker files moved to final phase, splitting
	// and collapsing completed). The judge runs AFTER clamping so its enhanced
	// commands aren't overwritten by structural transformations.
	f := ProfileFile{
		Version:     1,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Source:      "llm",
		Confidence:  confidence,
		Validation:  v,
	}
	if err := orchestrator.WriteRigWorkflowProfile(townRoot, rig, f.Validation, f.Source, f.Confidence); err != nil {
		return nil, err
	}

	// Step 2: Re-read the reified, clamped profile so the judge operates on the
	// final stable phase structure — not the raw LLM extraction.
	path := ProfilePath(townRoot, rig)
	raw, err := os.ReadFile(path)
	if err != nil {
		return &f, nil
	}
	_ = json.Unmarshal(raw, &f)

	// Step 3: Read REQUIREMENTS.md for holistic behavioral verification.
	// specText was already loaded from SpecBundle above — reuse it.
	reqPath := RequirementsPath(townRoot, rig)
	reqRaw, _ := os.ReadFile(reqPath)
	reqText := string(reqRaw)
	if specText != "" || reqText != "" {
		log.Printf("[index] judge: loaded %d chars spec + %d chars req", len(specText), len(reqText))
	}

	// Step 4: Two-stage JUDGE pipeline on the clamped profile. Generator suggests
	// improvements, validator reviews each suggestion before applying. Spec/req text
	// is injected so verify commands test actual project behavior, not just file presence.
	// The force flag ensures JUDGE runs even if profile appears unchanged.
	f.Validation = JudgePhaseVerifyCommands(ctx, endpoint, model, validatorEndpoint, validatorModel, f.Validation, specText, reqText)

	// Step 5: Write again WITHOUT re-clamping. ClampProfileValidation is idempotent
	// at this point (phase structure already stable) and re-running it would reset
	// the judge's enhanced verify commands (IsPlaceholderOrMismatchedCommand flags
	// docker-compose/multi-cd commands as mismatched). The judge already operates
	// on the clamped profile, so its command updates must survive verbatim.
	if err := orchestrator.WriteRigWorkflowProfileClamped(townRoot, rig, f.Validation, f.Source, f.Confidence, false); err != nil {
		return nil, err
	}

	// Re-read final on-disk version for the returned ProfileFile.
	raw, err = os.ReadFile(path)
	if err != nil {
		return &f, nil
	}
	_ = json.Unmarshal(raw, &f)
	return &f, nil
}

func indexSpecContent(ctx context.Context, endpoint, model, spec string) (orchestrator.WorkflowValidation, string, error) {
	chunks := splitSpecIntoChunks(spec)
	if len(chunks) == 1 {
		return LLMExtractProfile(ctx, endpoint, model, chunks[0])
	}
	var parts []orchestrator.WorkflowValidation
	confidence := "medium"
	for i, chunk := range chunks {
		v, conf, err := LLMExtractProfile(ctx, endpoint, model, chunk)
		if err != nil {
			return orchestrator.WorkflowValidation{}, "", fmt.Errorf("chunk %d/%d: %w", i+1, len(chunks), err)
		}
		parts = append(parts, v)
		if conf == "low" {
			confidence = "low"
		} else if conf == "high" && confidence != "low" {
			confidence = "high"
		}
	}
	return mergeIndexedProfiles(parts), confidence, nil
}
