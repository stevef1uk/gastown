package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

var (
	gluedNativeToolRE   = regexp.MustCompile(`(?i)(>>>>>>>\s*REPLACE|---END\s+EDIT|---END\s+WRITE)\s*(CMD:|READ:|EDIT:|WRITE:)`)
	gluedCmdToToolRE    = regexp.MustCompile(`(?i)(CMD:\s*)(READ:|EDIT:|WRITE:)`)
	cmdGluedToToolRE    = regexp.MustCompile(`(?i)(CMD:\s+.+?)\s+(EDIT:|WRITE:|READ:)`)
	inlineToolRE        = regexp.MustCompile(`([^\s\n])(READ:|EDIT:|WRITE:)`)
	bdListLimitValueRE  = regexp.MustCompile(`(?i)--limit(?:=|\s+)(\S+)`)
	bdListWordRE        = regexp.MustCompile(`(?i)\bbd\s+list\b`)
	bdListStatusGluedRE = regexp.MustCompile(`(?i)--status=([a-z_,]+)\([^)]*\)`)
	bdBeadNumericIDRE   = regexp.MustCompile(`^\d+$`)
	// MiniMax sometimes leaks its channel sentinel into command text:
	//   CMD: ls ...]<]minimax[>[<tool_call>
	// Treat the sentinel as a line break so it cannot reach /bin/sh.
	minimaxChannelMarkerRE = regexp.MustCompile(`(?i)\]?<\]minimax\[>\[?`)
)

// preprocessOrchestratedResponse normalizes glued CMD/READ/EDIT markers before parsing.
func preprocessOrchestratedResponse(response string) string {
	response, restoreHeredocs := protectResponseHeredocBodies(response)
	response = stripChannelMarkers(response)
	response = stripMinimaxChannelMarkers(response)
	response = unwrapJSONOrchestratedCommands(response)
	response = unwrapJSONCommandArray(response)
	// Some LLMs emit command arrays as {"cmds": [...]} inline with prose instead
	// of CMD: lines. Convert those so the executor can run them (e.g. the Mayor
	// reading SPEC/architecture/plan during review recovery).
	response = unwrapCmdsJSONArray(response)
	response = unwrapJSONActionCommands(response)
	response = unwrapFunctionToolCalls(response)
	response = normalizeGluedWriteBody(response)
	response = unwrapAngleBracketCMD(response)
	response = stripFunctionalCommandsTags(response)
	response = normalizeGluedCMDMarkers(response)
	response = gluedNativeToolRE.ReplaceAllString(response, "$1\n$2")
	response = gluedCmdToToolRE.ReplaceAllString(response, "$1\n$2")
	response = cmdGluedToToolRE.ReplaceAllString(response, "$1\n$2")
	response = inlineToolRE.ReplaceAllString(response, "$1\n$2")
	response = unwrapMarkdownInlineToolLines(response)
	response = unwrapMarkdownBoldToolLines(response)
	response = unwrapMarkdownFencedToolBlocks(response)
	response = stripMarkdownFenceOnlyLines(response)
	response = unwrapJSONToolCallCommand(response)
	response = unwrapDSMLToolCalls(response)
	response = unwrapFunctionToolCalls(response)
	response = stripLeakedXMLToolTags(response)
	response = unwrapCmdTagToolCalls(response)
	response = unwrapJSONToolCallsFSM(response)
	response = unwrapMarkdownFenceToolCalls(response)
	response = normalizeNativeEditEndLines(response)
	return restoreHeredocs(response)
}

func protectResponseHeredocBodies(response string) (string, func(string) string) {
	lines := strings.Split(response, "\n")
	var replacements []string
	for i := 0; i < len(lines); i++ {
		term := detectHeredocTerm(lines[i])
		if term == "" {
			continue
		}
		start := i + 1
		end := start
		for end < len(lines) && strings.TrimSpace(lines[end]) != term {
			end++
		}
		if end == len(lines) {
			break
		}
		for j := start; j < end; j++ {
			key := "GT_HEREDOC_PAYLOAD_" + strconv.Itoa(j) + "_END"
			for strings.Contains(response, key) {
				key += "_"
			}
			replacements = append(replacements, key, lines[j])
			lines[j] = key
		}
		i = end
	}
	return strings.Join(lines, "\n"), strings.NewReplacer(replacements...).Replace
}

// stripChannelMarkers removes LLM channel/role markers like <|message|>, <|start|>,
// <|channel|>analysis that some models emit inline with CMD/EDIT/READ lines.
// Each tag is replaced with \n\n (blank line) so that the script accumulator in
// parseLLMResponse flushes the current command and ignores the prose that follows.
// The LLM often emits the entire response as ONE physical line (no \n), using
// channel markers as separators between commands and internal reasoning prose.
//
// Without replacement:
//
//	--limit=0proseCMD: next --flag    (unknown flag, shell error)
//
// With \n (single newline):
//
//	--limit=0\nprose                  (inScript=true slurps "prose" into cmd)
//
// With \n\n (blank line, this):
//
//	--limit=0\n\nprose                (blank line flushes script, prose ignored)
var channelMarkerRE = regexp.MustCompile(`<\|[^|]+\|>`)

func stripChannelMarkers(s string) string {
	return channelMarkerRE.ReplaceAllString(s, "\n\n")
}

func stripMinimaxChannelMarkers(s string) string {
	return minimaxChannelMarkerRE.ReplaceAllString(s, "\n\n")
}

// unwrapJSONOrchestratedCommands converts {"CMD":"..."} / {"cmd":"..."} lines local LLMs emit into CMD: lines.
func unwrapJSONOrchestratedCommands(response string) string {
	var out []string
	for _, line := range strings.Split(response, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			out = append(out, line)
			continue
		}
		if cmd := jsonOrchestratedCommand(trimmed); cmd != "" {
			out = append(out, "CMD: "+cmd)
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func jsonOrchestratedCommand(line string) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return ""
	}
	for _, key := range []string{"CMD", "cmd", "Cmd"} {
		raw, ok := obj[key]
		if !ok || len(raw) == 0 {
			continue
		}
		var cmd string
		if err := json.Unmarshal(raw, &cmd); err != nil || strings.TrimSpace(cmd) == "" {
			continue
		}
		return strings.TrimSpace(cmd)
	}
	return ""
}

// unwrapJSONActionCommands converts {"action":"CMD","command":"..."} / {"action":"READ","path":"..."}
// JSON objects that some models emit into inline CMD:/READ: markers.
func unwrapJSONActionCommands(response string) string {
	var out []string
	for _, line := range strings.Split(response, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			out = append(out, line)
			continue
		}
		converted := convertJSONActionCommand(trimmed)
		if converted != "" {
			out = append(out, converted)
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func convertJSONActionCommand(line string) string {
	var obj struct {
		Action  string `json:"action"`
		Command string `json:"command"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return ""
	}
	switch strings.ToUpper(obj.Action) {
	case "CMD", "COMMAND":
		if cmd := strings.TrimSpace(obj.Command); cmd != "" {
			lower := strings.ToLower(cmd)
			if strings.HasPrefix(lower, "read:") || strings.HasPrefix(lower, "edit:") ||
				strings.HasPrefix(lower, "write:") || strings.HasPrefix(lower, "cmd:") {
				return cmd
			}
			return "CMD: " + cmd
		}
	case "READ":
		if path := strings.TrimSpace(obj.Path); path != "" {
			return "READ: " + path
		}
	case "EDIT":
		if path := strings.TrimSpace(obj.Path); path != "" {
			return "EDIT: " + path
		}
	case "WRITE":
		if path := strings.TrimSpace(obj.Path); path != "" {
			return "WRITE: " + path
		}
	}
	return ""
}

// unwrapJSONToolCallCommand converts {"toolCall":"toolCall","tool":"CMD","arguments":{"command":"..."}}
// JSON objects that some models emit as structured function call output.
func unwrapJSONToolCallCommand(response string) string {
	if !strings.Contains(response, `"toolCall"`) {
		return response
	}
	var obj struct {
		ToolCall  string `json:"toolCall"`
		Tool      string `json:"tool"`
		Arguments struct {
			Command string `json:"command"`
			Path    string `json:"path"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(response), &obj); err != nil {
		return response
	}
	if obj.ToolCall == "" || obj.Tool == "" {
		return response
	}
	switch strings.ToUpper(obj.Tool) {
	case "CMD":
		if cmd := strings.TrimSpace(obj.Arguments.Command); cmd != "" {
			return "CMD: " + cmd
		}
	case "READ":
		if path := strings.TrimSpace(obj.Arguments.Path); path != "" {
			return "READ: " + path
		}
	case "WRITE":
		if path := strings.TrimSpace(obj.Arguments.Path); path != "" {
			return "WRITE: " + path
		}
	}
	return response
}

// unwrapAngleBracketCMD converts `<CMD: command>`, `<CMD: command</CMD>`, and
// multi-line `<CMD>\ncommand\n</CMD>` to `CMD: command`.
// Some models emit XML-style tags around CMD lines instead of the plain CMD: prefix.
func unwrapAngleBracketCMD(response string) string {
	if !strings.Contains(response, "<CMD:") && !strings.Contains(response, "<cmd:") &&
		!strings.Contains(response, "<CMD>") && !strings.Contains(response, "<cmd>") {
		return response
	}
	var out []string
	inCMDBlock := false
	for _, line := range strings.Split(response, "\n") {
		trimmed := strings.TrimSpace(line)
		upper := strings.ToUpper(trimmed)
		if strings.HasPrefix(trimmed, "</CMD>") || strings.HasPrefix(trimmed, "</cmd>") {
			inCMDBlock = false
			continue
		}
		if strings.HasPrefix(upper, "<CMD:") {
			inner := strings.TrimSpace(trimmed[5:]) // after "<CMD:"
			// Strip trailing `>` (self-closing tag) or `</CMD>` (tag pair).
			if idx := strings.Index(inner, "</CMD>"); idx >= 0 {
				inner = strings.TrimSpace(inner[:idx])
			} else {
				inner = strings.TrimSuffix(inner, ">")
			}
			if inner != "" {
				out = append(out, "CMD: "+inner)
				continue
			}
		}
		if upper == "<CMD>" || upper == "<CMD />" {
			inCMDBlock = true
			continue
		}
		// Handle inline <CMD>text</CMD> on a single line.
		if strings.HasPrefix(upper, "<CMD>") && strings.Contains(upper, "</CMD>") {
			inner := strings.TrimSpace(trimmed[5:]) // after "<CMD>"
			if idx := strings.Index(strings.ToUpper(inner), "</CMD>"); idx >= 0 {
				inner = strings.TrimSpace(inner[:idx])
			}
			if inner != "" {
				out = append(out, "CMD: "+inner)
				continue
			}
		}
		if inCMDBlock {
			if trimmed != "" {
				out = append(out, "CMD: "+trimmed)
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// stripFunctionalCommandsTags removes <functional_commands>, <invoke_tool>, <tool_call>,
// <arg_value>, and similar XML tags that some LLMs emit around command blocks. These tags
// are not valid CMD: markup and cause bash syntax errors when they leak into shell commands.
func stripFunctionalCommandsTags(response string) string {
	lower := strings.ToLower(response)
	if !strings.Contains(lower, "<functional_commands") &&
		!strings.Contains(lower, "<invoke_tool") &&
		!strings.Contains(lower, "</invoke_tool") &&
		!strings.Contains(lower, "<tool_call") &&
		!strings.Contains(lower, "</tool_call") &&
		!strings.Contains(lower, "<arg_value") &&
		!strings.Contains(lower, "</arg_value") &&
		!strings.Contains(lower, "<arg_key") &&
		!strings.Contains(lower, "</arg_key") {
		return response
	}
	var out []string
	for _, line := range strings.Split(response, "\n") {
		trimmed := strings.TrimSpace(line)
		upper := strings.ToUpper(trimmed)
		// Strip any line that is just an XML tool tag (open, close, or self-closing)
		if upper == "<FUNCTIONAL_COMMANDS>" || upper == "</FUNCTIONAL_COMMANDS>" ||
			upper == "<FUNCTIONAL_COMMANDS />" || upper == "<FUNCTIONAL_COMMANDS/>" ||
			upper == "<INVOKE_TOOL>" || upper == "</INVOKE_TOOL>" ||
			upper == "<INVOKE_TOOL />" || upper == "<INVOKE_TOOL/>" ||
			upper == "<TOOL_CALL>" || upper == "</TOOL_CALL>" ||
			upper == "<TOOL_CALL />" || upper == "<TOOL_CALL/>" ||
			upper == "<ARG_VALUE>" || upper == "</ARG_VALUE>" ||
			upper == "<ARG_KEY>" || upper == "</ARG_KEY>" ||
			(strings.HasPrefix(upper, "<FUNCTIONAL_COMMANDS") && strings.HasSuffix(upper, "/>")) {
			continue
		}
		// Handle inline tags: split on wrapper tags with blank lines so glued prose/commands separate cleanly.
		cleaned := line
		for _, tag := range []string{
			"<functional_commands>", "</functional_commands>",
			"<functional_commands />", "<functional_commands/>",
			"<FUNCTIONAL_COMMANDS>", "</FUNCTIONAL_COMMANDS>",
			"<FUNCTIONAL_COMMANDS />", "<FUNCTIONAL_COMMANDS/>",
			"<invoke_tool>", "</invoke_tool>",
			"<invoke_tool />", "<invoke_tool/>",
			"<INVOKE_TOOL>", "</INVOKE_TOOL>",
			"<INVOKE_TOOL />", "<INVOKE_TOOL/>",
			"<tool_call>", "</tool_call>",
			"<tool_call />", "<tool_call/>",
			"<TOOL_CALL>", "</TOOL_CALL>",
			"<TOOL_CALL />", "<TOOL_CALL/>",
			"<arg_value>", "</arg_value>",
			"<ARG_VALUE>", "</ARG_VALUE>",
			"<arg_key>", "</arg_key>",
			"<ARG_KEY>", "</ARG_KEY>",
		} {
			cleaned = strings.ReplaceAll(cleaned, tag, "\n\n")
		}
		cleaned = strings.TrimSpace(cleaned)
		if cleaned != "" {
			out = append(out, cleaned)
		} else if strings.TrimSpace(line) == "" {
			out = append(out, "")
		}
	}
	return strings.Join(out, "\n")
}

var leakedXMLToolTagRE = regexp.MustCompile(`(?i)</?(?:arg_value|arg_key|tool_call|parameter|function|invoke_tool|functional_commands)(?:\b|=)[^>]*>`)

// stripLeakedXMLToolTags removes unmatched XML tool-call residue (e.g. stray </parameter>,
// </function>, </arg_value>, or unclosed <function=END_RESPONSE>) outside native WRITE/EDIT
// bodies after structured XML tool-call unwrapping has already run.
func stripLeakedXMLToolTags(response string) string {
	if !leakedXMLToolTagRE.MatchString(response) {
		return response
	}
	lines := strings.Split(response, "\n")
	var out []string
	inWrite := false
	inEdit := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		upper := strings.ToUpper(trimmed)
		if inWrite {
			out = append(out, line)
			if upper == "---END WRITE---" {
				inWrite = false
			}
			continue
		}
		if inEdit {
			out = append(out, line)
			if isNativeEditEndMarker(trimmed) || isShortNativeEditEndMarker(trimmed) {
				inEdit = false
			}
			continue
		}
		if strings.HasPrefix(upper, "WRITE:") {
			inWrite = true
			out = append(out, line)
			continue
		}
		if strings.HasPrefix(upper, "EDIT:") {
			inEdit = true
			out = append(out, line)
			continue
		}
		if leakedXMLToolTagRE.MatchString(line) {
			cleaned := leakedXMLToolTagRE.ReplaceAllString(line, "\n\n")
			for _, part := range strings.Split(cleaned, "\n") {
				out = append(out, strings.TrimSpace(part))
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// JSON arrays that some LLMs (e.g. Gemini) emit natively. Converts to inline CMD:/READ:/EDIT:/WRITE: markers.
func unwrapJSONCommandArray(response string) string {
	if !strings.Contains(response, `"commands"`) {
		return response
	}
	var obj struct {
		Commands []struct {
			Keystrokes string `json:"keystrokes"`
			Cmd        string `json:"cmd"`
		} `json:"commands"`
	}
	if err := json.Unmarshal([]byte(response), &obj); err != nil {
		return response
	}
	if len(obj.Commands) == 0 {
		return response
	}
	// Extract just the commands and append them as inline markers to the response
	var parts []string
	for _, c := range obj.Commands {
		s := strings.TrimSpace(c.Keystrokes)
		if s == "" {
			s = strings.TrimSpace(c.Cmd)
		}
		if s == "" {
			continue
		}
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "read:") || strings.HasPrefix(lower, "edit:") ||
			strings.HasPrefix(lower, "write:") || strings.HasPrefix(lower, "cmd:") {
			parts = append(parts, s)
		} else {
			parts = append(parts, "CMD: "+s)
		}
	}
	if len(parts) == 0 {
		return response
	}
	return response + "\n" + strings.Join(parts, "\n")
}

// unwrapCmdsJSONArray converts {"cmds": [...]} command envelopes that some LLMs
// emit inline with prose (instead of CMD: lines) into CMD: lines so the executor
// can run them. The original JSON block is left in place as prose; only the
// extracted commands are appended as executable CMD: lines.
func unwrapCmdsJSONArray(response string) string {
	if !strings.Contains(response, `"cmds"`) {
		return response
	}
	runes := []rune(response)
	var parts []string
	for i := 0; i < len(runes); i++ {
		if runes[i] != '{' {
			continue
		}
		depth := 0
		inStr := false
		esc := false
		end := -1
		for j := i; j < len(runes); j++ {
			c := runes[j]
			switch {
			case inStr:
				if esc {
					esc = false
				} else if c == '\\' {
					esc = true
				} else if c == '"' {
					inStr = false
				}
			case c == '"':
				inStr = true
			case c == '{':
				depth++
			case c == '}':
				depth--
				if depth == 0 {
					end = j
				}
			}
			if end != -1 {
				break
			}
		}
		if end == -1 {
			continue
		}
		objText := string(runes[i : end+1])
		if !strings.Contains(objText, `"cmds"`) {
			i = end + 1
			continue
		}
		var obj struct {
			Cmds []string `json:"cmds"`
		}
		if err := json.Unmarshal([]byte(objText), &obj); err != nil {
			i = end + 1
			continue
		}
		for _, c := range obj.Cmds {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			parts = append(parts, "CMD: "+c)
		}
		i = end + 1
	}
	if len(parts) == 0 {
		return response
	}
	return response + "\n" + strings.Join(parts, "\n")
}

// unwrapDSMLToolCalls converts DSML XML tool call blocks into CMD: lines.
// Some LLMs emit <DSML><invoke name="bash"><parameter name="command" string="true">CMD</parameter></invoke></DSML>
func unwrapDSMLToolCalls(response string) string {
	if !strings.Contains(response, "<DSML") && !strings.Contains(response, ff+"DSML"+ff) {
		return response
	}
	tcs := parseDSML(response)
	if len(tcs) == 0 {
		return response
	}
	var out []string
	for _, tc := range tcs {
		out = append(out, tc.Tool+": "+tc.Content)
	}
	return response + "\n" + strings.Join(out, "\n")
}

// normalizeNativeEditEndLines fixes common model typos (e.g. >>>>>> REPLACE → >>>>>>> REPLACE).
func normalizeNativeEditEndLines(response string) string {
	var out []string
	for _, line := range strings.Split(response, "\n") {
		if isShortNativeEditEndMarker(strings.TrimSpace(line)) {
			out = append(out, nativeEditEndMarker)
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// unwrapFunctionToolCalls converts <Function><functionName>cmdi</functionName><functionArgs>{...}</functionArgs></Function>
// blocks into CMD: lines. Some LLMs emit this XML format for tool calls.
func unwrapFunctionToolCalls(response string) string {
	if !strings.Contains(response, "<invoke") && !strings.Contains(response, "<function=") {
		return response
	}
	// Replace <function=...>...</function> blocks in place so downstream
	// parseFunctionXML does not extract the same block a second time.
	if strings.Contains(response, "<function=") {
		var b strings.Builder
		remain := response
		for {
			start := strings.Index(remain, "<function=")
			if start < 0 {
				b.WriteString(remain)
				break
			}
			gt := strings.IndexByte(remain[start:], '>')
			if gt < 0 {
				b.WriteString(remain)
				break
			}
			bodyStart := start + gt + 1
			endRel := strings.Index(remain[bodyStart:], "</function>")
			if endRel < 0 {
				b.WriteString(remain)
				break
			}
			blockEnd := bodyStart + endRel + len("</function>")
			b.WriteString(remain[:start])
			tcs := parseFunctionXML(remain[start:blockEnd])
			for _, tc := range tcs {
				if content := strings.TrimSpace(tc.Content); content != "" {
					b.WriteString("\n")
					b.WriteString(tc.Tool)
					b.WriteString(": ")
					b.WriteString(content)
					b.WriteString("\n")
				}
			}
			remain = remain[blockEnd:]
		}
		response = b.String()
	}
	if !strings.Contains(response, "<invoke") {
		return response
	}
	tcs := parseFunctionXML(response)
	if len(tcs) == 0 {
		return response
	}
	var out []string
	for _, tc := range tcs {
		content := strings.TrimSpace(tc.Content)
		if content == "" {
			continue
		}
		out = append(out, tc.Tool+": "+content)
	}
	if len(out) == 0 {
		return response
	}
	return response + "\n" + strings.Join(out, "\n")
}

func unwrapCmdTagToolCalls(response string) string {
	if !strings.Contains(response, "<cmd>") && !strings.Contains(response, "<CMD>") {
		return response
	}
	tcs := parseCmdTag(response)
	if len(tcs) == 0 {
		return response
	}
	var out []string
	for _, tc := range tcs {
		out = append(out, tc.Tool+": "+tc.Content)
	}
	return response + "\n" + strings.Join(out, "\n")
}

func unwrapJSONToolCallsFSM(response string) string {
	if !strings.Contains(response, `"tool_calls"`) && !strings.Contains(response, `"function"`) {
		return response
	}
	tcs := parseJSON(response)
	if len(tcs) == 0 {
		return response
	}
	var out []string
	for _, tc := range tcs {
		out = append(out, tc.Tool+": "+tc.Content)
	}
	return response + "\n" + strings.Join(out, "\n")
}

func unwrapMarkdownFenceToolCalls(response string) string {
	if !strings.Contains(response, "```") {
		return response
	}
	tcs := parseMarkdownFence(response)
	if len(tcs) == 0 {
		return response
	}
	var out []string
	for _, tc := range tcs {
		out = append(out, tc.Tool+": "+tc.Content)
	}
	return response + "\n" + strings.Join(out, "\n")
}

var gluedWriteBodyRE = regexp.MustCompile(`(?i)^(WRITE:\s*\S+)\s+(package\s|import\s|from\s|#include\b|<\?php\b)`)

func normalizeGluedWriteBody(response string) string {
	var out []string
	for _, line := range strings.Split(response, "\n") {
		if m := gluedWriteBodyRE.FindStringSubmatch(line); len(m) >= 2 {
			out = append(out, m[1])
			rest := strings.TrimSpace(line[len(m[1]):])
			out = append(out, rest)
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// isShortNativeEditEndMarker reports >>>>>> REPLACE (six arrows) and similar typos.
func isShortNativeEditEndMarker(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" || strings.EqualFold(line, nativeEditEndMarker) || strings.EqualFold(line, "---END EDIT---") {
		return false
	}
	upper := strings.ToUpper(line)
	if !strings.HasSuffix(upper, "REPLACE") {
		return false
	}
	i := 0
	for i < len(upper) && upper[i] == '>' {
		i++
	}
	if i < 6 || i >= 7 {
		return false
	}
	rest := strings.TrimSpace(upper[i:])
	return rest == "REPLACE"
}

// stripMarkdownFenceOnlyLines removes ``` / ```go lines models wrap around EDIT bodies.
func stripMarkdownFenceOnlyLines(response string) string {
	var out []string
	for _, line := range strings.Split(response, "\n") {
		t := strings.TrimSpace(line)
		if t == "```" || strings.HasPrefix(t, "```") && len(strings.TrimSpace(strings.TrimPrefix(t, "```"))) <= 12 {
			lang := strings.TrimSpace(strings.TrimPrefix(t, "```"))
			switch strings.ToLower(lang) {
			case "", "go", "golang", "python", "py", "bash", "sh", "shell", "text", "json",
				"diff", "patch", "md", "markdown", "ts", "typescript", "js", "javascript",
				"html", "css", "yaml", "yml", "sql":
				continue
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// stripOrchestratedShellBackticks removes markdown backticks that break /bin/sh (EOF in backquote substitution).
func stripOrchestratedShellBackticks(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	for i := 0; i < 6; i++ {
		changed := false
		if len(cmd) >= 2 && strings.HasPrefix(cmd, "`") && strings.HasSuffix(cmd, "`") {
			inner := strings.TrimSpace(cmd[1 : len(cmd)-1])
			if !strings.Contains(inner, "`") {
				cmd = inner
				changed = true
			}
		}
		if strings.HasPrefix(cmd, "`") {
			if j := strings.Index(cmd[1:], "`"); j >= 0 {
				cmd = strings.TrimSpace(cmd[1 : 1+j])
				changed = true
			} else {
				cmd = strings.TrimSpace(cmd[1:])
				changed = true
			}
		}
		if strings.HasSuffix(cmd, "`") {
			cmd = strings.TrimSpace(cmd[:len(cmd)-1])
			changed = true
		}
		if strings.HasPrefix(strings.ToUpper(cmd), "CMD:") {
			cmd = strings.TrimSpace(cmd[4:])
			changed = true
		}
		if !changed {
			break
		}
	}
	return strings.TrimSpace(cmd)
}

// unwrapMarkdownFencedToolBlocks unwraps ```go / ```python fences around CMD:/EDIT:/READ:/WRITE: blocks.
func unwrapMarkdownFencedToolBlocks(response string) string {
	lines := strings.Split(response, "\n")
	var out []string
	inFence := false
	var fenceLang string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") {
				inner := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				upper := strings.ToUpper(inner)
				if strings.HasPrefix(upper, "CMD:") || strings.HasPrefix(upper, "READ:") ||
					strings.HasPrefix(upper, "EDIT:") || strings.HasPrefix(upper, "WRITE:") {
					parts := strings.SplitN(inner, " ", 2)
					if len(parts) == 2 {
						out = append(out, strings.ToUpper(parts[0])+" "+parts[1])
					} else {
						out = append(out, strings.ToUpper(inner))
					}
					continue
				}
				prevIsBareCMD := false
				if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "CMD:" {
					prevIsBareCMD = true
					out = out[:len(out)-1]
				}
				if isMarkdownToolFenceLang(inner) || upper == "CMD" || prevIsBareCMD {
					inFence = true
					if prevIsBareCMD || upper == "CMD" {
						fenceLang = "CMD"
					} else {
						fenceLang = upper
					}
					continue
				}
			}
			out = append(out, line)
			continue
		}
		if trimmed == "```" {
			inFence = false
			fenceLang = ""
			continue
		}
		if fenceLang == "CMD" {
			if !strings.HasPrefix(trimmed, "CMD:") {
				out = append(out, "CMD: "+line)
			} else {
				out = append(out, line)
			}
		} else {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func isMarkdownToolFenceLang(lang string) bool {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "", "go", "golang", "python", "py", "bash", "sh", "shell", "json", "text":
		return true
	default:
		return false
	}
}

func unwrapSingleBacktickLine(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && strings.HasPrefix(s, "`") && strings.HasSuffix(s, "`") {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return ""
}

func looksLikeOrchestratedShellLine(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "{") {
		return false
	}
	lower := strings.ToLower(s)
	for _, p := range []string{"bd ", "export ", "cd ", "go ", "cat ", "bash ", "curl ", "chmod ", "ls "} {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return strings.Contains(lower, " && ") &&
		(strings.Contains(lower, "bd ") || strings.Contains(lower, "go "))
}

// FormatMalformedNativeEditFeedback reports EDIT: blocks missing <<<<<<< SEARCH (common model mistake).
func FormatMalformedNativeEditFeedback(response string) string {
	lines := strings.Split(response, "\n")
	var msgs []string
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		upper := strings.ToUpper(trimmed)
		if !strings.HasPrefix(upper, "EDIT:") {
			continue
		}
		path := strings.TrimSpace(trimmed[len("EDIT:"):])
		if path != "" && !orchestrator.IsValidImplementBeadPath(path) {
			msgs = append(msgs, "EDIT: rejected prose path "+strconv.Quote(path)+" — output a real path on its own line, e.g. EDIT: linkshelf/internal/api/handlers_test.go (no markdown fences or tutorial text on the EDIT: line)")
			continue
		}
		hasSearch := false
		for j := i + 1; j < len(lines) && j < i+40; j++ {
			t := strings.TrimSpace(lines[j])
			tu := strings.ToUpper(t)
			if strings.HasPrefix(tu, "EDIT:") || strings.HasPrefix(tu, "WRITE:") ||
				strings.HasPrefix(tu, "READ:") || strings.HasPrefix(tu, "CMD:") {
				break
			}
			if t == nativeEditSearchMarker || strings.HasPrefix(t, "<<<<<<<") {
				hasSearch = true
				break
			}
			if t == nativeEditReplaceMarker || strings.HasPrefix(t, ">>>>>>>") ||
				isNativeEditEndMarker(t) {
				break
			}
		}
		if !hasSearch {
			msgs = append(msgs, "EDIT: "+path+" is missing "+nativeEditSearchMarker+" / ======= before >>>>>>> REPLACE — copy from ### Current file on disk, then retry.")
			continue
		}
		if extra := formatDoubleEqualsEditFeedback(lines, i); extra != "" {
			msgs = append(msgs, extra)
		}
	}
	if strings.Contains(strings.ToUpper(response), "---END EDIT---") {
		msgs = append(msgs, "Do not use ---END EDIT--- — end EDIT blocks with a line containing only "+nativeEditEndMarker)
	}
	if len(msgs) == 0 {
		return ""
	}
	return strings.TrimSpace("Malformed EDIT (not applied):\n- " + strings.Join(msgs, "\n- "))
}

// unwrapMarkdownInlineToolLines strips `CMD:` / `EDIT:` lines wrapped in markdown backticks.
func unwrapMarkdownInlineToolLines(response string) string {
	var out []string
	for _, line := range strings.Split(response, "\n") {
		trimmed := strings.TrimSpace(line)
		upper := strings.ToUpper(trimmed)
		if strings.HasPrefix(upper, "CMD:") || strings.HasPrefix(upper, "READ:") ||
			strings.HasPrefix(upper, "EDIT:") || strings.HasPrefix(upper, "WRITE:") {
			out = append(out, line)
			continue
		}
		if inner := unwrapSingleBacktickLine(trimmed); inner != "" && looksLikeOrchestratedShellLine(inner) {
			if !strings.HasPrefix(strings.ToUpper(inner), "CMD:") {
				out = append(out, "CMD: "+inner)
			} else {
				out = append(out, inner)
			}
			continue
		}
		unwrapped := unwrapMarkdownInlineCode(trimmed)
		u := strings.ToUpper(strings.TrimSpace(unwrapped))
		if strings.HasPrefix(u, "CMD:") || strings.HasPrefix(u, "READ:") ||
			strings.HasPrefix(u, "EDIT:") || strings.HasPrefix(u, "WRITE:") {
			// Preserve leading whitespace on the original line when present.
			if i := strings.Index(line, trimmed); i >= 0 {
				out = append(out, line[:i]+unwrapped)
			} else {
				out = append(out, unwrapped)
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// unwrapMarkdownBoldToolLines strips `**` from `**CMD: ...**` or `**CMD:` (common model mistake).
func unwrapMarkdownBoldToolLines(response string) string {
	var out []string
	for _, line := range strings.Split(response, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "**") {
			inner := strings.TrimPrefix(trimmed, "**")
			inner = strings.TrimSuffix(inner, "**")
			inner = strings.TrimSpace(inner)
			upper := strings.ToUpper(inner)
			if strings.HasPrefix(upper, "CMD:") || strings.HasPrefix(upper, "READ:") ||
				strings.HasPrefix(upper, "EDIT:") || strings.HasPrefix(upper, "WRITE:") {
				out = append(out, normalizeOrchestratedToolLabel(inner))
				continue
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func unwrapMarkdownInlineCode(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && strings.HasPrefix(s, "`") && strings.HasSuffix(s, "`") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if strings.HasPrefix(inner, "`") && strings.HasSuffix(inner, "`") && len(inner) >= 2 {
			inner = strings.TrimSpace(inner[1 : len(inner)-1])
		}
		return inner
	}
	// Trailing backtick from `CMD: ...` prose (common model mistake).
	if strings.HasPrefix(strings.ToUpper(s), "CMD:") || strings.HasPrefix(strings.ToUpper(s), "EDIT:") ||
		strings.HasPrefix(strings.ToUpper(s), "WRITE:") || strings.HasPrefix(strings.ToUpper(s), "READ:") {
		return strings.TrimRight(s, "`")
	}
	return s
}

// scrubNativeEditLinesFromShellCommand drops lines like ---END EDIT--- the model glues after CMD blocks.
func scrubNativeEditLinesFromShellCommand(cmd string) (string, bool) {
	var kept []string
	changed := false
	for _, line := range strings.Split(cmd, "\n") {
		if isOrchestratedShellNoiseLine(line) {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	out := strings.TrimSpace(strings.Join(kept, "\n"))
	if out == "" {
		return cmd, false
	}
	return out, changed
}

// normalizeOrchestratedToolLabel fixes `CMD:** export` (markdown bold glued to colon).
func normalizeOrchestratedToolLabel(line string) string {
	line = strings.TrimSpace(line)
	upper := strings.ToUpper(line)
	for _, prefix := range []string{"CMD:", "READ:", "EDIT:", "WRITE:"} {
		if !strings.HasPrefix(upper, prefix) {
			continue
		}
		rest := strings.TrimSpace(line[len(prefix):])
		rest = strings.TrimPrefix(rest, ":")
		rest = strings.TrimPrefix(rest, "**")
		rest = strings.TrimSpace(rest)
		return prefix + " " + rest
	}
	return line
}

// stripLeadingMarkdownBoldFromShell removes leading `**` the model pastes before shell commands.
func stripLeadingMarkdownBoldFromShell(cmd string) string {
	trimmed := strings.TrimSpace(cmd)
	for strings.HasPrefix(trimmed, "**") {
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "**"))
	}
	if strings.HasPrefix(strings.ToUpper(trimmed), "CMD:") {
		trimmed = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(trimmed[4:]), ":"))
	}
	return trimmed
}

var (
	trailingStarsRE = regexp.MustCompile(`\*{1,3}\s*$`)
	htmlNoiseTagsRE = regexp.MustCompile(`(?i)</?(?:br|summary|details|code|pre|span|div|p|arg_value|arg_key|tool_call|parameter|function|invoke|invoke_tool|functional_commands)(?:\b|=|/)[^>]*>`)
)

func stripHTMLTagsFromShellCommand(cmd string) string {
	if !strings.Contains(cmd, "<") || !strings.Contains(cmd, ">") {
		return cmd
	}
	return strings.TrimSpace(htmlNoiseTagsRE.ReplaceAllString(cmd, ""))
}

// stripDSMLTrailer drops DeepSeek tool-call markup (e.g. "</｜DSML｜ parameter>"
// or "</｜｜DSML｜｜ parameter>") that models leak onto the end of a CMD: line.
func stripDSMLTrailer(cmd string) string {
	i := strings.Index(cmd, "｜DSML｜")
	if i < 0 {
		return cmd
	}
	head := strings.TrimRight(cmd[:i], "｜")
	head = strings.TrimSuffix(head, "</")
	head = strings.TrimSuffix(head, "<")
	return strings.TrimSpace(head)
}

// sanitizeOrchestratedShellCommand trims model prose/JSON glued onto shell commands.
func sanitizeOrchestratedShellCommand(cmd string) (string, bool) {
	changed := false
	if stripped := stripLeadingMarkdownBoldFromShell(cmd); stripped != cmd {
		cmd = stripped
		changed = true
	}
	if scrubbed, ok := scrubNativeEditLinesFromShellCommand(cmd); ok {
		cmd = scrubbed
		changed = true
	}
	if stripped := stripOrchestratedShellBackticks(cmd); stripped != cmd {
		cmd = stripped
		changed = true
	}
	if stripped := stripHTMLTagsFromShellCommand(cmd); stripped != cmd {
		cmd = stripped
		changed = true
	}
	if stripped := stripDSMLTrailer(cmd); stripped != cmd {
		cmd = stripped
		changed = true
	}
	if fixed, ok := trimJSONGluedToShellCommand(cmd); ok {
		cmd = fixed
		changed = true
	}
	if fixed, ok := trimProseGluedAfterGoTestEllipsis(cmd); ok {
		cmd = fixed
		changed = true
	}
	if fixed, ok := trimProseGluedAfterGoBuildEllipsis(cmd); ok {
		cmd = fixed
		changed = true
	}
	// bd list --limit fixes stay in rewriteBdListLimit (CmdRewrites), not here — injecting
	// --limit=0 during parse broke tests and changes commands that already omit --limit by design.
	// Strip trailing ** from model markdown-bold leakage (e.g. "pytest**").
	cmd = trailingStarsRE.ReplaceAllString(cmd, "")
	return strings.TrimSpace(cmd), changed
}

func trimJSONGluedToShellCommand(cmd string) (string, bool) {
	for _, needle := range []string{`{"outcome"`, `{" outcome"`} {
		if i := strings.Index(cmd, needle); i > 0 {
			return strings.TrimSpace(cmd[:i]), true
		}
	}
	if i := strings.Index(cmd, "{"); i > 0 {
		rest := strings.TrimSpace(cmd[i:])
		if strings.HasPrefix(rest, "{") && (strings.Contains(rest, `"outcome"`) || strings.Contains(rest, `"summary"`)) {
			return strings.TrimSpace(cmd[:i]), true
		}
		if rest == "{}" || rest == "{ }" {
			return strings.TrimSpace(cmd[:i]), true
		}
	}
	return cmd, false
}

// proseAfterExtRE matches when a file extension is immediately followed by an
// English sentence-starting word with no delimiter (e.g. "SPEC.mdThe arch...").
// This catches the common model mistake of gluing reasoning prose after a CMD.
var proseAfterExtRE = regexp.MustCompile(`(?i)(\.[a-z]{2,4})(The\s+(?:architecture|document|tool|project|above|following|next|previous|current)|We\s+(?:need|can|will|have|are|should|must)|This\s+(?:is|was|has)|It\s+(?:is|was|has|seems)|Let's\s+(?:try|see|test)|So\s+(?:the|let's)|In\s+(?:earlier|summary|order))`)

// proseThoughtRE matches reasoning/thought tags or tokens glued to a file extension or quote.
var proseThoughtRE = regexp.MustCompile(`(?i)(\.[a-z]{2,4}|["'])(?:</?thought>|thought\b|thinking\b).*$`)

// stripTrailingProse removes English prose glued to the end of a shell command
// (common model mistake when the LLM continues reasoning on the same line).
func stripTrailingProse(cmd string) string {
	if m := proseThoughtRE.FindStringSubmatchIndex(cmd); len(m) >= 4 {
		return strings.TrimSpace(cmd[:m[3]])
	}
	if m := proseAfterExtRE.FindStringSubmatch(cmd); len(m) >= 3 {
		ext := m[1]   // .md, .go, etc.
		prose := m[2] // "The architecture...", "We need...", etc.
		// Find the extension in the command and truncate at that point.
		if idx := strings.Index(cmd, ext+prose); idx >= 0 {
			return strings.TrimSpace(cmd[:idx+len(ext)])
		}
	}
	return cmd
}

func trimProseGluedAfterGoTestEllipsis(cmd string) (string, bool) {
	return trimProseGluedAfterGoSubcommandEllipsis(cmd, "go test")
}

func trimProseGluedAfterGoBuildEllipsis(cmd string) (string, bool) {
	return trimProseGluedAfterGoSubcommandEllipsis(cmd, "go build")
}

func trimProseGluedAfterGoSubcommandEllipsis(cmd, subcmd string) (string, bool) {
	lower := strings.ToLower(cmd)
	idx := strings.Index(lower, subcmd)
	if idx < 0 {
		return cmd, false
	}
	segment := cmd[idx:]
	dot := strings.Index(segment, "...")
	if dot < 0 {
		return cmd, false
	}
	end := idx + dot + 3
	if end >= len(cmd) {
		return cmd, false
	}
	r := cmd[end]
	if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
		return strings.TrimSpace(cmd[:end]), true
	}
	return cmd, false
}

// sanitizeBdListCommand fixes --limit glued with prose and ensures --limit=0 when missing.
func sanitizeBdListCommand(cmd string) (string, bool) {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "bd list") {
		return cmd, false
	}
	changed := false
	if cleaned := stripCommandOutputArtifacts(cmd); cleaned != cmd {
		cmd = cleaned
		changed = true
		lower = strings.ToLower(cmd)
	}
	if m := bdListLimitValueRE.FindStringSubmatch(cmd); len(m) >= 2 {
		val := strings.TrimSpace(m[1])
		digits := limitDigitsPrefix(val)
		if digits != "" && digits != val {
			cmd = strings.Replace(cmd, m[0], "--limit="+digits, 1)
			changed = true
		}
	}
	if fixed, ok := fixBdListGluedToWord(cmd); ok {
		cmd = fixed
		changed = true
	}
	if !strings.Contains(strings.ToLower(cmd), "--limit") {
		cmd = bdListWordRE.ReplaceAllString(cmd, "bd list --limit=0")
		changed = true
	}
	return cmd, changed
}

// stripCommandOutputArtifacts removes pasted tool output from shell commands (e.g. "(no output)").
func stripCommandOutputArtifacts(cmd string) string {
	for _, junk := range []string{"(exit 0, no output)", "(no output)"} {
		cmd = strings.ReplaceAll(cmd, junk, "")
	}
	cmd = bdListStatusGluedRE.ReplaceAllString(cmd, "--status=$1")
	return strings.TrimSpace(cmd)
}

func fixBdListGluedToWord(cmd string) (string, bool) {
	lower := strings.ToLower(cmd)
	idx := strings.Index(lower, "bd list")
	if idx < 0 {
		return cmd, false
	}
	rest := cmd[idx+len("bd list"):]
	if rest == "" || rest[0] == ' ' || rest[0] == '-' {
		return cmd, false
	}
	return cmd[:idx+len("bd list")] + " --limit=0 " + strings.TrimSpace(rest), true
}

func limitDigitsPrefix(val string) string {
	var b strings.Builder
	for _, c := range val {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		} else {
			break
		}
	}
	return b.String()
}

func isBdInfrastructureFailure(cmdErr error, output string) bool {
	text := strings.ToLower(strings.TrimSpace(output))
	if cmdErr != nil {
		text += " " + strings.ToLower(cmdErr.Error())
	}
	return strings.Contains(text, "failed to open database") ||
		(strings.Contains(text, "database ") && strings.Contains(text, "not found on dolt"))
}

func isNativeEditEndMarker(line string) bool {
	t := strings.TrimSpace(line)
	if t == nativeEditEndMarker || strings.EqualFold(t, "---END EDIT---") {
		return true
	}
	return isShortNativeEditEndMarker(t)
}

// formatDoubleEqualsEditFeedback detects git-merge style EDIT bodies (two ======= dividers).
func formatDoubleEqualsEditFeedback(lines []string, editLine int) string {
	equals := 0
	sawSearch := false
	for j := editLine + 1; j < len(lines) && j < editLine+80; j++ {
		t := strings.TrimSpace(lines[j])
		tu := strings.ToUpper(t)
		if strings.HasPrefix(tu, "EDIT:") || strings.HasPrefix(tu, "WRITE:") ||
			strings.HasPrefix(tu, "CMD:") {
			break
		}
		if t == nativeEditSearchMarker || strings.HasPrefix(t, "<<<<<<<") {
			sawSearch = true
			continue
		}
		if sawSearch && t == nativeEditReplaceMarker {
			equals++
		}
		if isNativeEditEndMarker(t) {
			break
		}
	}
	if equals < 2 {
		return ""
	}
	return "EDIT: uses two " + nativeEditReplaceMarker + " lines (git-merge style) — use exactly one SEARCH block, one " + nativeEditReplaceMarker + ", then >>>>>>> REPLACE"
}

// isOrchestratedShellNoiseLine reports a single-line token that must never run as shell
// (native edit terminators the model emits without CMD:).
func isOrchestratedShellNoiseLine(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" {
		return false
	}
	if isNativeEditEndMarker(t) || isOrchestratedNativeToolLine(t) {
		return true
	}
	lower := strings.ToLower(t)
	if lower == "thought" || lower == "</thought>" || lower == "<thought>" || lower == "thinking" || lower == "</thinking>" || lower == "<thinking>" {
		return true
	}
	upper := strings.ToUpper(t)
	if strings.HasPrefix(upper, "<<<<<<<") || strings.HasPrefix(upper, ">>>>>>>") || t == "=======" {
		return true
	}
	// Polecat free models often emit "---END CMD---" / "---END WRITE---" / "---END EDIT---"
	// after CMD blocks (native-tool style). These are noise if executed as shell.
	if strings.HasPrefix(upper, "---END") {
		return true
	}
	return false
}

// isOrchestratedNativeToolLine reports READ:/EDIT:/WRITE:/LEARN: markers that must never run as shell.
func isOrchestratedNativeToolLine(line string) bool {
	t := strings.TrimSpace(line)
	upper := strings.ToUpper(t)
	return strings.HasPrefix(upper, "READ:") ||
		strings.HasPrefix(upper, "EDIT:") ||
		strings.HasPrefix(upper, "WRITE:") ||
		isOrchestratedLearnLine(t)
}

// stripNativeToolBlocksForCmdParse removes native tool blocks so WRITE/EDIT bodies are not executed as shell.
func stripNativeToolBlocksForCmdParse(response string) string {
	lines := strings.Split(response, "\n")
	var kept []string
	skip := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		upper := strings.ToUpper(t)
		if isOrchestratedLearnLine(t) {
			skip = false
			continue
		}
		if isOrchestratedNativeToolLine(line) || strings.HasPrefix(upper, "<<<<<<<") {
			skip = true
			continue
		}
		if skip {
			if isStrayFileTerminatorLine(t) || isNativeEditEndMarker(t) {
				skip = false
				continue
			}
			if strings.HasPrefix(upper, "CMD:") {
				skip = false
				kept = append(kept, line)
			}
			continue
		}
		if t == "=======" || strings.HasPrefix(upper, ">>>>>>>") {
			skip = true
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// sanitizeNativeFileContent strips markdown fences and stray heredoc/WRITE terminators
// the model often appends to EDIT/WRITE bodies or heredoc file content.
func sanitizeNativeFileContent(content string) string {
	if content == "" {
		return content
	}
	hadTrailingNL := strings.HasSuffix(content, "\n")
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	changed := false
	for {
		trimChanged := false
		for len(lines) > 0 {
			first := strings.TrimSpace(lines[0])
			if strings.HasPrefix(first, "```") || isNativeEditArtifactLine(first) {
				lines = lines[1:]
				trimChanged = true
				continue
			}
			break
		}
		for len(lines) > 0 {
			last := strings.TrimSpace(lines[len(lines)-1])
			if last == "```" || isStrayFileTerminatorLine(last) || isNativeEditArtifactLine(last) {
				lines = lines[:len(lines)-1]
				trimChanged = true
				continue
			}
			break
		}
		if !trimChanged {
			break
		}
		changed = true
	}
	if !changed {
		return content
	}
	out := strings.Join(lines, "\n")
	if hadTrailingNL && len(lines) > 0 {
		out += "\n"
	}
	return out
}

// stripMarkdownCodeFencesFromSource removes outer ```lang / ``` wrappers (one pass).
func stripMarkdownCodeFencesFromSource(content string) string {
	return sanitizeNativeFileContent(content)
}

func isStrayFileTerminatorLine(line string) bool {
	switch strings.ToUpper(strings.TrimSpace(line)) {
	case "EOF", "EOT", "END", "---":
		return true
	}
	t := strings.TrimSpace(line)
	return strings.EqualFold(t, nativeEditWriteEnd) ||
		strings.EqualFold(t, "---END EDIT---") ||
		strings.EqualFold(t, "---END WRITE---")
}

// ToolCall represents an extracted tool invocation from any format.
type ToolCall struct {
	Tool    string
	Content string
}

var ff = "\uFF5C"

// mapToolName maps various LLM tool names to canonical codes.
func mapToolName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "cmd", "command", "cmdi", "shell", "exec", "exec_command", "run_command", "execute_command", "run_shell_command":
		return "CMD"
	case "read", "read_file":
		return "READ"
	case "write", "write_file", "wf":
		return "WRITE"
	case "edit", "edit_file", "ef":
		return "EDIT"
	default:
		return ""
	}
}

// parseOrchestrated tries all sub-parsers in priority order and combines unique results.
func parseOrchestrated(s string) []ToolCall {
	var result []ToolCall
	seen := make(map[string]bool)
	add := func(tcs []ToolCall) {
		for _, tc := range tcs {
			key := tc.Tool + ":" + tc.Content
			if !seen[key] {
				seen[key] = true
				result = append(result, tc)
			}
		}
	}
	add(parseDSML(s))
	add(parseFunctionXML(s))
	add(parseCmdTag(s))
	add(parseJSON(s))
	add(parseMarkdownFence(s))
	return result
}

func findToolName(block string) string {
	// Try <invoke name="X"> or <｜DSML｜invoke name="X"
	prefixes := []string{`<invoke name="`, `<` + ff + `DSML` + ff + `invoke name="`}
	for _, p := range prefixes {
		i := strings.Index(block, p)
		if i >= 0 {
			start := i + len(p)
			end := strings.IndexByte(block[start:], '"')
			if end >= 0 {
				return block[start : start+end]
			}
		}
	}
	return ""
}

func extractDSMLParams(block string) map[string]string {
	params := make(map[string]string)
	// Standard <parameter name="X" ...>content</parameter>
	paramPattern := `<parameter name="`
	rest := block
	for {
		i := strings.Index(rest, paramPattern)
		if i < 0 {
			break
		}
		rest = rest[i+len(paramPattern):]
		j := strings.IndexByte(rest, '"')
		if j < 0 {
			break
		}
		name := rest[:j]
		rest = rest[j+1:]
		gt := strings.IndexByte(rest, '>')
		if gt < 0 {
			break
		}
		content := rest[gt+1:]
		closeTag := "</parameter>"
		k := strings.Index(content, closeTag)
		if k >= 0 {
			params[name] = content[:k]
			rest = content[k+len(closeTag):]
		}
	}
	// DSML style: ｜DSML｜parameter name="X" ...>content</｜DSML｜parameter>
	dsmlPattern := ff + `DSML` + ff + `parameter name="`
	rest = block
	for {
		i := strings.Index(rest, dsmlPattern)
		if i < 0 {
			break
		}
		rest = rest[i+len(dsmlPattern):]
		j := strings.IndexByte(rest, '"')
		if j < 0 {
			break
		}
		name := rest[:j]
		rest = rest[j+1:]
		gt := strings.IndexByte(rest, '>')
		if gt < 0 {
			break
		}
		content := rest[gt+1:]
		closeTag := "</" + ff + `DSML` + ff + `parameter>`
		k := strings.Index(content, closeTag)
		if k >= 0 {
			params[name] = content[:k]
			rest = content[k+len(closeTag):]
		}
	}
	return params
}

func extractDSMLParamByTool(params map[string]string, tool string) string {
	var keys []string
	switch tool {
	case "CMD":
		keys = []string{"command", "cmd", "shell", "bash"}
	case "READ", "WRITE", "EDIT":
		keys = []string{"file_path", "path", "fp"}
	}
	for _, k := range keys {
		if v, ok := params[k]; ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func extractStandardDSMLBlock(block string) ToolCall {
	toolName := findToolName(block)
	if toolName == "" {
		return ToolCall{}
	}
	tool := mapToolName(toolName)
	if tool == "" {
		return ToolCall{}
	}
	params := extractDSMLParams(block)
	content := extractDSMLParamByTool(params, tool)
	if content == "" {
		return ToolCall{}
	}
	return ToolCall{Tool: tool, Content: content}
}

func extractDeepSeekDSMLBlock(block string) []ToolCall {
	var result []ToolCall
	lines := strings.Split(block, "\n")
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		invokePrefix := "<" + ff + `DSML` + ff + `invoke name="`
		if !strings.HasPrefix(trimmed, invokePrefix) {
			continue
		}
		rest := trimmed[len(invokePrefix):]
		end := strings.IndexByte(rest, '"')
		if end < 0 {
			continue
		}
		toolName := rest[:end]
		tool := mapToolName(toolName)
		if tool == "" {
			continue
		}
		// Collect all params for this invoke
		params := make(map[string]string)
		i++
		for i < len(lines) {
			inner := strings.TrimSpace(lines[i])
			// Check for next invoke or end of wrapper
			if strings.HasPrefix(inner, invokePrefix) ||
				strings.HasPrefix(inner, "</"+ff+"DSML"+ff+"tool_calls>") {
				i--
				break
			}
			// Check for close invoke marker
			if strings.HasPrefix(inner, "/"+ff+"DSML"+ff+"invoke") ||
				strings.HasPrefix(inner, "</"+ff+"DSML"+ff+"invoke>") {
				break
			}
			// Extract parameter content
			lineParams := extractDSMLParams(lines[i])
			for k, v := range lineParams {
				params[k] = v
			}
			i++
		}
		content := extractDSMLParamByTool(params, tool)
		if content != "" {
			result = append(result, ToolCall{Tool: tool, Content: content})
		}
	}
	return result
}

func parseDSML(s string) []ToolCall {
	var result []ToolCall
	remain := s
	for {
		// Try DeepSeek v4 format first: <｜DSML｜tool_calls>...</｜DSML｜tool_calls>
		dsmlWrapper := "<" + ff + `DSML` + ff + `tool_calls>`
		dsmlEnd := "</" + ff + `DSML` + ff + `tool_calls>`
		start := strings.Index(remain, dsmlWrapper)
		endTag := dsmlEnd
		if start < 0 {
			// Try standard: <DSML>...</DSML>
			start = strings.Index(remain, "<DSML")
			endTag = "</DSML>"
		}
		if start < 0 {
			break
		}
		end := strings.Index(remain[start:], endTag)
		if end < 0 {
			break
		}
		end += start + len(endTag)
		block := remain[start:end]
		if endTag == dsmlEnd {
			result = append(result, extractDeepSeekDSMLBlock(block)...)
		} else {
			if tc := extractStandardDSMLBlock(block); tc.Tool != "" {
				result = append(result, tc)
			}
		}
		remain = remain[end:]
	}
	return result
}

func parseFunctionXML(s string) []ToolCall {
	var result []ToolCall
	remain := s
	for {
		start := strings.Index(remain, "<invoke")
		if start < 0 {
			break
		}
		end := strings.Index(remain[start:], "</invoke>")
		if end < 0 {
			break
		}
		end += start + len("</invoke>")
		block := remain[start:end]
		tc := extractStandardDSMLBlock(block)
		if tc.Tool != "" {
			result = append(result, tc)
		}
		remain = remain[end:]
	}
	// Qwen3 / Nemotron / LFM XML tool calls:
	//   <function=CMD><parameter=shell>...</parameter></function>
	//   <function=CMD><parameter=command>...</parameter></function>
	//   <function=CMD><parameter>shell</parameter><parameter>...</parameter></function>
	remain = s
	for {
		start := strings.Index(remain, "<function=")
		if start < 0 {
			break
		}
		gt := strings.IndexByte(remain[start:], '>')
		if gt < 0 {
			break
		}
		name := strings.TrimSpace(strings.Trim(remain[start+len("<function="):start+gt], `"'`))
		bodyStart := start + gt + 1
		endRel := strings.Index(remain[bodyStart:], "</function>")
		if endRel < 0 {
			break
		}
		body := remain[bodyStart : bodyStart+endRel]
		remain = remain[bodyStart+endRel+len("</function>"):]

		tool := mapToolName(name)
		if tool == "" {
			continue
		}
		params := extractFunctionEqualsParams(body)
		content := extractDSMLParamByTool(params, tool)
		if content == "" && tool == "CMD" && len(params) == 1 {
			for k, v := range params {
				v = strings.TrimSpace(v)
				if v == "" {
					continue
				}
				switch k {
				case "script", "sh", "input", "code":
					content = v
				case "cd", "bd", "go", "cat", "ls", "grep", "sed":
					content = k + " " + v
				}
			}
		}
		if content != "" {
			result = append(result, ToolCall{Tool: tool, Content: content})
		}
	}
	return result
}

func extractFunctionEqualsParams(body string) map[string]string {
	params := make(map[string]string)
	// Named form: <parameter=shell>...</parameter>
	rest := body
	for {
		i := strings.Index(rest, "<parameter=")
		if i < 0 {
			break
		}
		rest = rest[i+len("<parameter="):]
		gt := strings.IndexByte(rest, '>')
		if gt < 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(strings.Trim(rest[:gt], `"'`)))
		rest = rest[gt+1:]
		k := strings.Index(rest, "</parameter>")
		if k < 0 {
			break
		}
		if key != "" {
			params[key] = strings.TrimSpace(rest[:k])
		}
		rest = rest[k+len("</parameter>"):]
	}
	if len(params) > 0 {
		return params
	}
	// Positional fallback: <parameter>shell</parameter><parameter>cmd...</parameter>
	var bare []string
	rest = body
	for {
		i := strings.Index(rest, "<parameter>")
		if i < 0 {
			break
		}
		rest = rest[i+len("<parameter>"):]
		k := strings.Index(rest, "</parameter>")
		if k < 0 {
			break
		}
		if v := strings.TrimSpace(rest[:k]); v != "" {
			bare = append(bare, v)
		}
		rest = rest[k+len("</parameter>"):]
	}
	if len(bare) == 2 {
		params[strings.ToLower(bare[0])] = bare[1]
	} else if len(bare) == 1 {
		params["cmd"] = bare[0]
	}
	return params
}

func parseCmdTag(s string) []ToolCall {
	var result []ToolCall
	remain := s
	for {
		start := strings.Index(remain, "<cmd>")
		if start < 0 {
			start = strings.Index(remain, "<CMD>")
		}
		if start < 0 {
			break
		}
		end := strings.Index(remain[start:], "</cmd>")
		if end < 0 {
			end = strings.Index(remain[start:], "</CMD>")
		}
		if end < 0 {
			break
		}
		end += start
		content := strings.TrimSpace(remain[start+5 : end])
		if content == "" {
			remain = remain[end:]
			continue
		}
		result = append(result, ToolCall{Tool: "CMD", Content: content})
		remain = remain[end:]
	}
	return result
}

func parseJSON(s string) []ToolCall {
	clean := s
	// Strip markdown code fence if present
	if strings.HasPrefix(clean, "```") || strings.HasPrefix(clean, "````") {
		lines := strings.Split(clean, "\n")
		first := strings.TrimSpace(lines[0])
		lang := strings.TrimSpace(first[3:])
		if strings.ToLower(lang) == "json" || lang == "" {
			// Find closing fence
			for i := len(lines) - 1; i > 0; i-- {
				if strings.TrimSpace(lines[i]) == "```" {
					clean = strings.TrimSpace(strings.Join(lines[1:i], "\n"))
					break
				}
			}
		}
	}

	// Try tool_calls format first
	var toolCallsObj struct {
		ToolCalls []struct {
			Name string                 `json:"name"`
			Args map[string]interface{} `json:"args"`
		} `json:"tool_calls"`
	}

	if err := json.Unmarshal([]byte(clean), &toolCallsObj); err == nil && len(toolCallsObj.ToolCalls) > 0 {
		var result []ToolCall
		for _, tc := range toolCallsObj.ToolCalls {
			tool := mapToolName(tc.Name)
			if tool == "" {
				continue
			}
			content := ""
			keys := []string{"cmd", "command", "file_path", "path", "fp"}
			for _, key := range keys {
				if v, ok := tc.Args[key]; ok {
					if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
						content = strings.TrimSpace(s)
						break
					}
				}
			}
			if content == "" {
				continue
			}
			result = append(result, ToolCall{Tool: tool, Content: content})
		}
		return result
	}

	// Try function format: {"function":"X","args":"..."} or {"function":"X","args":{...}}
	var funcObj struct {
		Function string          `json:"function"`
		Args     json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal([]byte(clean), &funcObj); err == nil && funcObj.Function != "" {
		tool := mapToolName(funcObj.Function)
		if tool != "" {
			content := ""
			// Try args as object
			var argsObj map[string]interface{}
			if err := json.Unmarshal(funcObj.Args, &argsObj); err == nil {
				keys := []string{"cmd", "command", "file_path", "path", "fp"}
				for _, key := range keys {
					if v, ok := argsObj[key]; ok {
						if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
							content = strings.TrimSpace(s)
							break
						}
					}
				}
			} else {
				// Try args as string (JSON string)
				var argsStr string
				if err := json.Unmarshal(funcObj.Args, &argsStr); err == nil {
					var inner map[string]interface{}
					if err := json.Unmarshal([]byte(argsStr), &inner); err == nil {
						keys := []string{"cmd", "command", "file_path", "path", "fp"}
						for _, key := range keys {
							if v, ok := inner[key]; ok {
								if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
									content = strings.TrimSpace(s)
									break
								}
							}
						}
					}
				}
			}
			if content != "" {
				return []ToolCall{{Tool: tool, Content: content}}
			}
		}
	}

	return nil
}

func parseMarkdownFence(s string) []ToolCall {
	var result []ToolCall
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "```") {
			lang := strings.TrimSpace(trimmed[3:])
			// Determine if this language indicates a tool command
			isShellLang := false
			switch strings.ToLower(lang) {
			case "", "bash", "sh", "shell":
				isShellLang = true
			}
			// Find closing fence
			j := i + 1
			for j < len(lines) {
				if strings.TrimSpace(lines[j]) == "```" {
					break
				}
				j++
			}
			if j < len(lines) {
				content := strings.TrimSpace(strings.Join(lines[i+1:j], "\n"))
				if isShellLang && content != "" {
					result = append(result, ToolCall{Tool: "CMD", Content: content})
				}
				i = j + 1
				continue
			}
		}
		i++
	}
	return result
}

// isNativeEditArtifactLine reports EDIT/WRITE marker lines the model glued into file bodies
// (e.g. "<<<<<<< EOF" from heredoc confusion, or "<<<<<<< SEARCH" before package).
func isNativeEditArtifactLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	if t == nativeEditSearchMarker || t == nativeEditReplaceMarker || t == nativeEditEndMarker {
		return true
	}
	if strings.HasPrefix(strings.ToUpper(t), "<<<<<<<") || strings.HasPrefix(t, ">>>>>>>") {
		return true
	}
	return t == "======="
}
