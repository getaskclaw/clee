package store

import (
	"regexp"
	"strings"
)

type DerivedItem struct {
	LineNo int
	Kind   string // "todo", "done", "decision"
	Text   string
}

var (
	reTodoCheckbox = regexp.MustCompile(`^\s*[-*+]\s+\[([ xX])\]\s+(.+)$`)
	reWikiLink     = regexp.MustCompile(`\[\[([^\]|]+)(?:\|[^\]]+)?\]\]`)
	reTagTodo      = regexp.MustCompile(`(?i)(?:^|\s)#todo(?:\s|$)`)
	reTagDecision  = regexp.MustCompile(`(?i)(?:^|\s)#decision(?:\s|$)`)
	reTagDossier   = regexp.MustCompile(`(?i)(?:^|\s)#dossier(?:\s|$)`)
)

// SplitFrontmatter splits an optional leading YAML frontmatter block (`---\n...\n---`)
// from the Markdown body. If no valid closing delimiter exists, hasFM is false.
func SplitFrontmatter(md string) (fm string, body string, hasFM bool) {
	fm, body, _, hasFM = splitFrontmatterWithOffset(md)
	return fm, body, hasFM
}

func splitFrontmatterWithOffset(md string) (fm string, body string, bodyLineOffset int, hasFM bool) {
	norm := strings.ReplaceAll(md, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return "", md, 0, false
	}
	rest := norm[4:]
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "---" || t == "..." {
			fm = strings.Join(lines[:i], "\n")
			body = strings.Join(lines[i+1:], "\n")
			// Opening "---" (1 line) + i frontmatter lines + closing "---" (1 line) = i + 2 lines before body.
			return fm, body, i + 2, true
		}
	}
	return "", md, 0, false
}

// ExtractFrontmatterValue returns a TOP-LEVEL (unindented) scalar value from YAML frontmatter.
// Nested keys (indented by spaces/tabs) are ignored so e.g. `source:\n  title: ...` or
// `nested:\n  dossier: true` cannot hijack top-level title or Dossier promotion.
// Inline unquoted `# comments` are stripped cleanly.
func ExtractFrontmatterValue(fm, key string) string {
	want := strings.ToLower(key) + ":"
	for _, raw := range strings.Split(fm, "\n") {
		if raw == "" {
			continue
		}
		// Strictly require top-level (zero leading indentation)
		if raw[0] == ' ' || raw[0] == '\t' || raw[0] == '#' || raw[0] == '-' {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(raw), want) {
			continue
		}
		return parseYAMLScalar(raw[len(want):])
	}
	return ""
}

func parseYAMLScalar(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Double-quoted YAML scalar
	if s[0] == '"' {
		var b strings.Builder
		escaped := false
		for i := 1; i < len(s); i++ {
			ch := s[i]
			if escaped {
				switch ch {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"', '\\', '/':
					b.WriteByte(ch)
				default:
					b.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				return strings.TrimSpace(b.String())
			}
			b.WriteByte(ch)
		}
		return strings.TrimSpace(b.String())
	}
	// Single-quoted YAML scalar ('' escapes ')
	if s[0] == '\'' {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return strings.TrimSpace(b.String())
			}
			b.WriteByte(s[i])
		}
		return strings.TrimSpace(b.String())
	}
	// Unquoted scalar: strip inline `# comment` (preceded by whitespace or at index 0)
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			s = s[:i]
			break
		}
	}
	return strings.TrimSpace(s)
}

func parseFenceOpen(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen || trimmed[0] != ch {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	return n >= minLen && strings.TrimSpace(trimmed[n:]) == ""
}

// IsDossier reports whether a note is marked for one-way publication to the
// downstream notes_dossier pipeline (via top-level frontmatter dossier/dossier_id/doc_type
// or an explicit #dossier tag outside ``` / ~~~ code fences).
func IsDossier(md string) bool {
	fm, body, hasFM := SplitFrontmatter(md)
	if hasFM {
		dVal := strings.ToLower(ExtractFrontmatterValue(fm, "dossier"))
		if dVal == "false" || dVal == "no" || dVal == "0" {
			return false
		}
		if dVal == "true" || dVal == "yes" || dVal == "1" {
			return true
		}
		if ExtractFrontmatterValue(fm, "dossier_id") != "" {
			return true
		}
		dt := strings.ToLower(ExtractFrontmatterValue(fm, "doc_type"))
		if dt == "dossier" || dt == "teardown" || dt == "research" {
			return true
		}
		tp := strings.ToLower(ExtractFrontmatterValue(fm, "type"))
		if tp == "dossier" {
			return true
		}
		status := strings.ToLower(ExtractFrontmatterValue(fm, "status"))
		if status == "published" && ExtractFrontmatterValue(fm, "topic") != "" {
			return true
		}
	}

	inFence := false
	var fenceChar byte
	fenceLen := 0
	for _, rawLine := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if !inFence {
			if fc, fl, ok := parseFenceOpen(trimmed); ok {
				inFence, fenceChar, fenceLen = true, fc, fl
				continue
			}
			if reTagDossier.MatchString(trimmed) {
				return true
			}
		} else if isFenceClose(trimmed, fenceChar, fenceLen) {
			inFence = false
		}
	}
	return false
}

// ExtractTitle derives a clean display title from Markdown content,
// properly skipping leading YAML frontmatter blocks and ignoring nested YAML keys.
func ExtractTitle(md string) string {
	fm, body, hasFM := SplitFrontmatter(md)
	if hasFM {
		if t := ExtractFrontmatterValue(fm, "title"); t != "" {
			return truncateRunes(t, 80)
		}
	}

	firstFallback := ""
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if !inFence {
			if fc, fl, ok := parseFenceOpen(line); ok {
				inFence, fenceChar, fenceLen = true, fc, fl
				continue
			}
		} else {
			if isFenceClose(line, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if line == "" || line == "---" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			trimmed := strings.TrimSpace(strings.TrimLeft(line, "#"))
			if trimmed != "" {
				return truncateRunes(trimmed, 80)
			}
		}
		if firstFallback == "" {
			firstFallback = line
		}
	}
	if firstFallback != "" {
		return truncateRunes(firstFallback, 80)
	}
	return "无标题笔记"
}

// ExtractDerived parses #todo / checkbox tasks, #decision lines, and [[wikilinks]]
// outside valid YAML frontmatter and ``` / ~~~ fenced code blocks.
// It reuses SplitFrontmatter so an unclosed leading "---" horizontal rule never
// swallows the rest of the document.
func ExtractDerived(md string) (items []DerivedItem, links []string) {
	seenLinks := map[string]struct{}{}
	inCodeFence := false
	var fenceChar byte
	fenceLen := 0

	norm := strings.ReplaceAll(md, "\r\n", "\n")
	_, body, lineOffset, hasFM := splitFrontmatterWithOffset(norm)
	scanText := norm
	if hasFM {
		scanText = body
	}

	lines := strings.Split(scanText, "\n")
	for idx, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if !inCodeFence {
			if fc, fl, ok := parseFenceOpen(trimmed); ok {
				inCodeFence, fenceChar, fenceLen = true, fc, fl
				continue
			}
		} else {
			if isFenceClose(trimmed, fenceChar, fenceLen) {
				inCodeFence = false
			}
			continue
		}

		lineNo := lineOffset + idx + 1
		if m := reTodoCheckbox.FindStringSubmatch(rawLine); len(m) == 3 {
			kind := "todo"
			if m[1] == "x" || m[1] == "X" {
				kind = "done"
			}
			items = append(items, DerivedItem{
				LineNo: lineNo,
				Kind:   kind,
				Text:   strings.TrimSpace(m[2]),
			})
		} else if reTagDecision.MatchString(trimmed) {
			clean := strings.TrimSpace(reTagDecision.ReplaceAllString(trimmed, " "))
			clean = strings.TrimLeft(clean, "-*+> ")
			if clean != "" {
				items = append(items, DerivedItem{
					LineNo: lineNo,
					Kind:   "decision",
					Text:   clean,
				})
			}
		} else if reTagTodo.MatchString(trimmed) {
			clean := strings.TrimSpace(reTagTodo.ReplaceAllString(trimmed, " "))
			clean = strings.TrimLeft(clean, "-*+> ")
			if clean != "" {
				items = append(items, DerivedItem{
					LineNo: lineNo,
					Kind:   "todo",
					Text:   clean,
				})
			}
		}

		for _, lm := range reWikiLink.FindAllStringSubmatch(rawLine, -1) {
			if len(lm) >= 2 {
				target := strings.TrimSpace(lm[1])
				if target != "" {
					if _, ok := seenLinks[target]; !ok {
						seenLinks[target] = struct{}{}
						links = append(links, target)
					}
				}
			}
		}
	}
	return items, links
}

// ToggleCheckboxLine toggles lineNo (1-based) between `- [ ] ` / `- [x] ` or `#todo` / `- [x] `.
func ToggleCheckboxLine(md string, lineNo int) (string, bool) {
	lines := strings.Split(md, "\n")
	if lineNo < 1 || lineNo > len(lines) {
		return md, false
	}
	line := lines[lineNo-1]
	if m := reTodoCheckbox.FindStringSubmatchIndex(line); len(m) == 6 {
		mark := line[m[2]:m[3]]
		replacement := "x"
		if mark == "x" || mark == "X" {
			replacement = " "
		}
		lines[lineNo-1] = line[:m[2]] + replacement + line[m[3]:]
		return strings.Join(lines, "\n"), true
	}
	if reTagTodo.MatchString(line) {
		clean := strings.TrimSpace(reTagTodo.ReplaceAllString(line, " "))
		clean = strings.TrimLeft(clean, "-*+ ")
		lines[lineNo-1] = "- [x] " + clean
		return strings.Join(lines, "\n"), true
	}
	return md, false
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
