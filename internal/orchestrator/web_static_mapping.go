package orchestrator

import (
	"path/filepath"
	"regexp"
	"strings"
)

// WebStaticMapping describes how root-relative static URLs map to files under web/.
type WebStaticMapping struct {
	// StaticURLPrefix is e.g. "/static" when GET /static/{file} serves web/{file}.
	StaticURLPrefix string
	// RootServeStatic allows /file.js → web/file.js when architecture serves web at URL root.
	RootServeStatic bool
}

var (
	staticRouteGETRE   = regexp.MustCompile(`(?i)\bGET\s+/static/\{[^}]+\}`)
	staticRouteTableRE = regexp.MustCompile(`(?im)\|\s*GET\s*\|\s*/static/\{[^}]+\}\s*\|`)
	staticMapsWebRE    = regexp.MustCompile(`(?i)/static/\{[^}]+\}[^\n|]*\bweb/\{`)
	rootStaticGETRE    = regexp.MustCompile(`(?i)\bGET\s+/\{[^}]+\}[^\n|]*\bweb/`)
	staticPathRefRE    = regexp.MustCompile("`"+`(?i)/static/\{[^}]+\}`+"`")
)

// ParseWebStaticMapping derives static URL rules from architecture/SPEC text.
func ParseWebStaticMapping(archText string) WebStaticMapping {
	m := WebStaticMapping{}
	lower := strings.ToLower(archText)
	hasStatic := staticRouteGETRE.MatchString(archText) ||
		staticRouteTableRE.MatchString(archText) ||
		staticPathRefRE.MatchString(archText) ||
		staticMapsWebRE.MatchString(archText) ||
		(strings.Contains(lower, "/static/{file}") && strings.Contains(lower, "web/{file}"))
	if hasStatic {
		m.StaticURLPrefix = "/static"
	}
	if rootStaticGETRE.MatchString(archText) ||
		(strings.Contains(lower, "web/") && strings.Contains(lower, "get /") && !hasStatic &&
			(strings.Contains(lower, "/app.js") || strings.Contains(lower, "at url root") || strings.Contains(lower, "serves `web/`"))) {
		m.RootServeStatic = true
	}
	if m.StaticURLPrefix == "" {
		m.RootServeStatic = true
	}
	return m
}

// LoadWebStaticMappingFromRig reads rig docs the same way smoke spec loading does.
func LoadWebStaticMappingFromRig(townRoot, rig string, _ WorkflowValidation) WebStaticMapping {
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	var merged strings.Builder
	for _, name := range []string{"architecture.md", "SPEC.md", "plan.md"} {
		body := readRigDoc(rigDir, name)
		if body == "" {
			continue
		}
		merged.WriteString(body)
		merged.WriteByte('\n')
	}
	return ParseWebStaticMapping(merged.String())
}

// WebDiskPathForURLRef maps a root-relative src/href to a path under webRoot.
// Relative refs resolve from the HTML file directory under webRoot.
func (m WebStaticMapping) WebDiskPathForURLRef(webRoot, htmlRel, ref string) string {
	ref = normalizeWebURLRef(ref)
	if ref == "" || strings.Contains(ref, "..") {
		return ""
	}
	if strings.HasPrefix(ref, "/") {
		if m.StaticURLPrefix != "" && strings.HasPrefix(ref, m.StaticURLPrefix+"/") {
			rest := strings.TrimPrefix(ref, m.StaticURLPrefix)
			rest = strings.TrimPrefix(rest, "/")
			if rest == "" {
				return ""
			}
			return filepath.Join(webRoot, filepath.FromSlash(rest))
		}
		if m.StaticURLPrefix != "" && !m.RootServeStatic {
			return ""
		}
		return filepath.Join(webRoot, filepath.FromSlash(strings.TrimPrefix(ref, "/")))
	}
	htmlDir := filepath.Dir(filepath.Join(webRoot, filepath.Base(filepath.ToSlash(htmlRel))))
	return filepath.Join(htmlDir, filepath.FromSlash(ref))
}

// WebDiskPathsForURLRef returns all valid candidate disk paths under webRoot for ref.
// When StaticURLPrefix (e.g. "/static") is set, apps may store assets either directly
// under web/<rest> or under web/static/<rest> (e.g. Go embed templates/* static/*).
func (m WebStaticMapping) WebDiskPathsForURLRef(webRoot, htmlRel, ref string) []string {
	primary := m.WebDiskPathForURLRef(webRoot, htmlRel, ref)
	if primary == "" {
		return nil
	}
	paths := []string{primary}
	norm := normalizeWebURLRef(ref)
	if strings.HasPrefix(norm, "/") && m.StaticURLPrefix != "" && strings.HasPrefix(norm, m.StaticURLPrefix+"/") {
		alt := filepath.Join(webRoot, filepath.FromSlash(strings.TrimPrefix(norm, "/")))
		if alt != primary {
			paths = append(paths, alt)
		}
	}
	return paths
}

func normalizeWebURLRef(ref string) string {
	ref = strings.TrimSpace(strings.Split(ref, "?")[0])
	return strings.Split(ref, "#")[0]
}

// SmokeURLForHTMLRef maps an index.html src/href to the root-relative URL runtime smoke should curl.
// Relative refs (app.js) follow architecture: /static/ when GET /static/{file} is defined.
func (m WebStaticMapping) SmokeURLForHTMLRef(ref string) string {
	ref = normalizeWebURLRef(ref)
	if ref == "" || strings.HasPrefix(ref, "http") || strings.HasPrefix(ref, "/api/") {
		return ""
	}
	if !strings.HasSuffix(strings.ToLower(ref), ".js") && !strings.HasSuffix(strings.ToLower(ref), ".css") {
		return ""
	}
	if strings.HasPrefix(ref, "/") {
		if m.StaticURLPrefix != "" && !m.RootServeStatic &&
			!strings.HasPrefix(ref, m.StaticURLPrefix+"/") {
			base := filepath.Base(ref)
			if base != "" && base != "." && base != "/" {
				return m.StaticURLPrefix + "/" + base
			}
		}
		return ref
	}
	base := filepath.ToSlash(filepath.Base(ref))
	if m.StaticURLPrefix != "" {
		return m.StaticURLPrefix + "/" + strings.TrimPrefix(base, "/")
	}
	return "/" + strings.TrimPrefix(base, "/")
}

// WebFileFromStaticURL maps a runtime smoke GET path (e.g. /static/app.js) to a layout-relative
// web file (e.g. linkshelf/web/app.js).
func WebFileFromStaticURL(urlPath string, m WebStaticMapping, layoutRoot string) string {
	urlPath = normalizeWebURLRef(urlPath)
	layoutRoot = strings.Trim(strings.TrimSpace(layoutRoot), "/")
	if urlPath == "" || layoutRoot == "" {
		return ""
	}
	prefix := strings.TrimSpace(m.StaticURLPrefix)
	if prefix == "" {
		prefix = "/static"
	}
	if !strings.HasPrefix(urlPath, prefix+"/") {
		return ""
	}
	rest := strings.TrimPrefix(urlPath, prefix)
	rest = strings.TrimPrefix(rest, "/")
	if rest == "" || strings.Contains(rest, "..") {
		return ""
	}
	return filepath.ToSlash(layoutRoot + "/web/" + rest)
}

// StaticRefMismatchHint returns a validation hint when ref disagrees with architecture mapping.
func (m WebStaticMapping) StaticRefMismatchHint(ref string) string {
	ref = normalizeWebURLRef(ref)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, m.StaticURLPrefix+"/") {
		return ""
	}
	lower := strings.ToLower(ref)
	if !strings.HasSuffix(lower, ".js") && !strings.HasSuffix(lower, ".css") {
		return ""
	}
	if !strings.HasPrefix(ref, "/") {
		if m.StaticURLPrefix != "" {
			suggested := m.StaticURLPrefix + "/" + ref
			return "architecture serves static files under " + m.StaticURLPrefix + "/ (use " + suggested + ", not " + ref + ")"
		}
		return ""
	}
	if m.StaticURLPrefix == "" {
		return ""
	}
	suggested := m.StaticURLPrefix + ref
	return "architecture defines static assets under " + m.StaticURLPrefix + "/ (use " + suggested + ", not " + ref + ")"
}
