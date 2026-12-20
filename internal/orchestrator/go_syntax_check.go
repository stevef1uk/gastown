package orchestrator

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// GoSourceBytesValid reports whether src is syntactically valid Go source.
func GoSourceBytesValid(src []byte) error {
	if len(strings.TrimSpace(string(src))) == 0 {
		return fmt.Errorf("empty source")
	}
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, "file.go", src, parser.ParseComments)
	return err
}

// ImplementGoFileCorrupted reports whether on-disk implement Go is missing, marker-only, or does not parse.
func ImplementGoFileCorrupted(townRoot, rig, relPath, layoutRoot string) bool {
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" || !strings.HasSuffix(relPath, ".go") {
		return false
	}
	mayorRig := filepath.Join(townRoot, rig, "mayor", "rig")
	resolved := ResolveImplementRelPathOnDisk(mayorRig, relPath, layoutRoot)
	abs := filepath.Join(mayorRig, filepath.FromSlash(resolved))
	data, err := os.ReadFile(abs)
	if err != nil {
		return false
	}
	return ImplementGoBytesCorrupted(data)
}

// ImplementGoBytesCorrupted reports whether bytes are unusable Go (empty, EDIT markers only, or syntax error).
func ImplementGoBytesCorrupted(data []byte) bool {
	if len(strings.TrimSpace(string(data))) == 0 {
		return true
	}
	if !strings.Contains(string(data), "package ") {
		return true
	}
	return GoSourceBytesValid(data) != nil
}

// GoFileAtMayorRigParses reports whether an on-disk implement file parses as Go.
func GoFileAtMayorRigParses(townRoot, rig, relPath string) bool {
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" || !strings.HasSuffix(relPath, ".go") {
		return true
	}
	abs := filepath.Join(townRoot, rig, "mayor", "rig", filepath.FromSlash(relPath))
	data, err := os.ReadFile(abs)
	if err != nil {
		return true
	}
	return !ImplementGoBytesCorrupted(data)
}

// FormatCorruptedGoFileRecoveryHint returns feedback when verify shows Go compiler
// syntax errors on one of the given .go files. Shell syntax errors (e.g. /bin/sh
// "syntax error near unexpected token") must not trigger false Go file corruption hints.
func FormatCorruptedGoFileRecoveryHint(cmdOutput string, paths []string) string {
	if !strings.Contains(cmdOutput, "syntax error") || IsQAAgentShellError(cmdOutput) {
		return ""
	}
	for _, p := range paths {
		if !strings.HasSuffix(p, ".go") {
			continue
		}
		if !goSyntaxErrorCitesFile(cmdOutput, p) {
			continue
		}
		return strings.TrimSpace(fmt.Sprintf(`### Corrupted Go file recovery
**%s** does not compile (stacked EDIT/search-replace fragments). Do **not** apply more small EDIT patches.

Replace the entire file in one shot:
- **WRITE:** %s`+"\n"+`then a complete, valid Go source body until `+"`---END WRITE---`"+`
- Match **Architecture contract**, **SPEC**, and **Codeindex symbols** exactly — do not invent alternate exported names.
- Then run **Verify** before `+"`bd close`"+`.`, p, p))
	}
	return ""
}

func goSyntaxErrorCitesFile(cmdOutput, relPath string) bool {
	base := filepath.Base(filepath.ToSlash(strings.TrimSpace(relPath)))
	if base == "" || base == "." || !strings.HasSuffix(base, ".go") {
		return false
	}
	needle := base + ":"
	for _, line := range strings.Split(cmdOutput, "\n") {
		if strings.Contains(line, "syntax error") && strings.Contains(line, needle) {
			return true
		}
	}
	return false
}
