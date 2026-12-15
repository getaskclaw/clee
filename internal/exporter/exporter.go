package exporter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/getaskclaw/clee/internal/store"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

var (
	ErrUnsupportedFormat = errors.New("unsupported export format")
	ErrNotConfigured     = errors.New("documd binary not configured or not found")

	reMediaPath             = regexp.MustCompile(`^/media/([A-Za-z0-9_-]{1,64})$`)
	reSafeStagedAsset       = regexp.MustCompile(`^assets/[A-Za-z0-9_-]{1,64}\.[a-z0-9]{1,8}$`)
	reSafeLang              = regexp.MustCompile(`^[A-Za-z0-9_+-]{1,32}$`)
	reHTMLStart             = regexp.MustCompile(`(?i)<([/!?a-zA-Z])`)
	reDiagramHTMLTag        = regexp.MustCompile(`(?is)<\s*/?\s*[a-zA-Z][^>]*>`)
	reDiagramClick          = regexp.MustCompile(`(?mi)(?:^|;)[ \t]*click\b[^\n]*`)
	reDiagramURL            = regexp.MustCompile(`(?i)\b(?:https?|file|ftp|data|javascript):[^\s"'<>)\]]+`)
	reDiagramLTEntity       = regexp.MustCompile(`(?i)&(?:#0*60|#x0*3c);`)
	rePlantUMLInclude       = regexp.MustCompile(`(?mi)^[ \t]*!include(?:_once|_many|url)?\b[^\n]*`)
	rePlantUMLLoadJSON      = regexp.MustCompile(`(?i)%load_json\s*\([^)]*\)`)
	reGraphvizResourceAttr  = regexp.MustCompile(`(?i)\b(?:image|shapefile|href|url)\s*=\s*(?:"[^"]*"|'[^']*'|[^\s,\]]+)`)
	reDiagramJSONResField   = regexp.MustCompile(`(?i)((?:^|[\s,{])["']?(?:url|baseurl|file|src|href|image|img|icon|backgroundimage|source|xlink:href)["']?\s*:\s*)(?:"([^"]*)"|'([^']*)')`)
	reDiagramProtoRelQuoted = regexp.MustCompile(`(?i)(["'])\s*//[^\s"'<>]+(["'])`)
	reLineStartBracket      = regexp.MustCompile(`(?m)^([ \t]{0,3})\[`)
	reNonWSToken            = regexp.MustCompile(`\S+`)
	reBacktickRun           = regexp.MustCompile("`+")
	diagramLanguages        = map[string]bool{
		"mermaid":     true,
		"mmd":         true,
		"plantuml":    true,
		"puml":        true,
		"wsd":         true,
		"dot":         true,
		"graphviz":    true,
		"gv":          true,
		"vega":        true,
		"vega-lite":   true,
		"vegalite":    true,
		"vl":          true,
		"echarts":     true,
		"infographic": true,
		"canvas":      true,
		"html":        true,
		"svg":         true,
		"drawio":      true,
		"slidev":      true,
		"d2":          true,
		"pikchr":      true,
		"wavedrom":    true,
		"nomnoml":     true,
		"ditaa":       true,
	}
	jsonDiagramLanguages = map[string]bool{
		"vega":      true,
		"vega-lite": true,
		"vegalite":  true,
		"vl":        true,
		"canvas":    true,
		"echarts":   true,
	}
	blockedDiagramJSONKeys = map[string]bool{
		"$schema":         true,
		"url":             true,
		"baseurl":         true,
		"file":            true,
		"src":             true,
		"href":            true,
		"image":           true,
		"img":             true,
		"icon":            true,
		"backgroundimage": true,
		"source":          true,
		"xlink:href":      true,
	}

	mdParser = goldmark.New(
		goldmark.WithExtensions(
			extension.GFM,
		),
	)
)

type AssetResolver func(id string) (diskPath string, ext string, err error)

type Result struct {
	Data        []byte
	ContentType string
	Extension   string
}

// Worker runs @markdown-viewer/documd as a strictly serialized (concurrency=1),
// short-lived subprocess with:
//   - real CommonMark + GFM AST parsing (goldmark) & canonical safe Markdown serialization
//   - diagram fenced-block HTML/URL scrubbing (prevents Mermaid embedded <img> SSRF/LFI)
//   - local /media/{id} staging into tmpDir/assets/
//   - minimal whitelisted cmd.Env (never leaks CLEE_TOKEN / CLEE_AGENT_TOKEN)
//   - --browser-arg "--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1"
//   - strict exit==0 validation & unconditional temp cleanup
type Worker struct {
	BinPath    string
	ChromePath string
	Timeout    time.Duration
	sem        chan struct{}
}

func New(binPath, chromePath string, timeout time.Duration) *Worker {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &Worker{
		BinPath:    binPath,
		ChromePath: chromePath,
		Timeout:    timeout,
		sem:        make(chan struct{}, 1), // hard concurrency=1 guard
	}
}

func formatMeta(format string) (contentType, ext string, ok bool) {
	switch strings.ToLower(format) {
	case "docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "docx", true
	case "pdf":
		return "application/pdf", "pdf", true
	case "html":
		return "text/html; charset=utf-8", "html", true
	case "epub":
		return "application/epub+zip", "epub", true
	case "svg":
		return "image/svg+xml", "svg", true
	default:
		return "", "", false
	}
}

// Export renders markdown into docx/pdf/html/epub/svg via isolated @markdown-viewer/documd CLI.
func (w *Worker) Export(ctx context.Context, markdown, format string, resolver AssetResolver) (*Result, error) {
	ct, ext, ok := formatMeta(format)
	if !ok {
		return nil, ErrUnsupportedFormat
	}
	bin := w.resolveBin()
	if bin == "" {
		return nil, ErrNotConfigured
	}

	select {
	case w.sem <- struct{}{}:
		defer func() { <-w.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	tmpDir, err := os.MkdirTemp("", "clee-export-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	preparedMD, err := prepareMarkdownForExport(markdown, tmpDir, resolver)
	if err != nil {
		return nil, err
	}

	inPath := filepath.Join(tmpDir, "note.md")
	outPath := filepath.Join(tmpDir, "note."+ext)
	if err := os.WriteFile(inPath, []byte(preparedMD), 0o600); err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, w.Timeout)
	defer cancel()

	args := []string{
		inPath,
		outPath,
		"--browser-arg",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
	}
	if w.ChromePath != "" {
		args = append(args, "--chrome", w.ChromePath)
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = tmpDir
	cmd.Env = minimalSubprocessEnv(tmpDir)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("documd export failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, fmt.Errorf("read export artifact: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("documd produced empty output")
	}

	return &Result{
		Data:        data,
		ContentType: ct,
		Extension:   ext,
	}, nil
}

// minimalSubprocessEnv constructs a strict allowlist environment for the Chromium subprocess,
// ensuring CLEE_TOKEN, CLEE_AGENT_TOKEN, SSH keys, and other host secrets never leak.
func minimalSubprocessEnv(tmpDir string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmpDir,
		"TMPDIR=" + tmpDir,
		"XDG_CACHE_HOME=" + filepath.Join(tmpDir, "cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(tmpDir, "config"),
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	}
	for _, keep := range []string{"PLAYWRIGHT_BROWSERS_PATH", "NODE_PATH", "FONTCONFIG_PATH", "FONTCONFIG_FILE"} {
		if v := os.Getenv(keep); v != "" {
			env = append(env, keep+"="+v)
		}
	}
	return env
}

// prepareMarkdownForExport parses Markdown using goldmark's full CommonMark + GFM AST
// and emits canonical, strictly sanitized Markdown. Because reference definitions,
// nested-bracket images, mismatched backticks, and HTML blocks/inlines are resolved by
// the real CommonMark parser rather than regexes, parser-differential SSRF/LFI bypasses
// are eliminated structurally.
func prepareMarkdownForExport(md, tmpDir string, resolver AssetResolver) (string, error) {
	assetsOutDir := filepath.Join(tmpDir, "assets")
	staged := map[string]string{}

	stageMedia := func(rawTarget string) (string, bool) {
		mm := reMediaPath.FindStringSubmatch(strings.TrimSpace(rawTarget))
		if len(mm) != 2 {
			return "", false
		}
		id := mm[1]
		if rel, ok := staged[id]; ok {
			return rel, true
		}
		if resolver == nil {
			return "", false
		}
		diskPath, ext, err := resolver(id)
		if err != nil {
			return "", false
		}
		data, err := os.ReadFile(diskPath)
		if err != nil {
			return "", false
		}
		if err := os.MkdirAll(assetsOutDir, 0o700); err != nil {
			return "", false
		}
		rel := "assets/" + id + "." + ext
		if err := os.WriteFile(filepath.Join(tmpDir, rel), data, 0o600); err != nil {
			return "", false
		}
		staged[id] = rel
		return rel, true
	}

	// Strip optional leading YAML frontmatter before CommonMark parsing
	// (documd hides frontmatter by default, and stripping avoids Setext heading confusion).
	_, body, _ := store.SplitFrontmatter(md)
	cleanBody := strings.ReplaceAll(body, "\r\n", "\n")
	// Strip ASCII record/unit separators so internal placeholder tokens are mathematically unforgeable.
	cleanBody = strings.ReplaceAll(cleanBody, "\x1e", "")
	cleanBody = strings.ReplaceAll(cleanBody, "\x1f", "")
	src := []byte(cleanBody)

	doc := mdParser.Parser().Parse(text.NewReader(src))
	s := &safeSerializer{
		src:        src,
		stageMedia: stageMedia,
	}
	prepared := s.renderBlocks(doc)
	if err := verifySafeExportMarkdown(prepared); err != nil {
		return "", err
	}
	return prepared, nil
}

// verifySafeExportMarkdown performs a mandatory second-pass CommonMark + GFM AST parse
// on the serialized note.md before documd ever touches it, failing closed if ANY
// second-order image, raw HTML, unsafe link, autolink, or diagram vector survived.
func verifySafeExportMarkdown(preparedMD string) error {
	src := []byte(preparedMD)
	doc := mdParser.Parser().Parse(text.NewReader(src))
	var verifyErr error
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || verifyErr != nil {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.HTMLBlock, *ast.RawHTML:
			verifyErr = errors.New("export security invariant failed: raw HTML in serialized output")
			return ast.WalkStop, nil

		case *ast.Image:
			dest := strings.TrimSpace(string(node.Destination))
			if !reSafeStagedAsset.MatchString(dest) {
				verifyErr = fmt.Errorf("export security invariant failed: unapproved image destination %q", dest)
				return ast.WalkStop, nil
			}

		case *ast.Link:
			dest := strings.TrimSpace(string(node.Destination))
			decoded := strings.TrimSpace(html.UnescapeString(dest))
			okDest := strings.HasPrefix(dest, "#") || isSafeExternalURL(dest)
			okDecoded := strings.HasPrefix(decoded, "#") || isSafeExternalURL(decoded)
			if !okDest || !okDecoded {
				verifyErr = fmt.Errorf("export security invariant failed: unsafe link destination %q", dest)
				return ast.WalkStop, nil
			}

		case *ast.AutoLink:
			rawURL := strings.TrimSpace(string(node.URL(src)))
			decoded := strings.TrimSpace(html.UnescapeString(rawURL))
			if !isSafeExternalURL(rawURL) || !isSafeExternalURL(decoded) {
				verifyErr = fmt.Errorf("export security invariant failed: unsafe autolink %q", rawURL)
				return ast.WalkStop, nil
			}

		case *ast.FencedCodeBlock:
			lang := strings.ToLower(strings.TrimSpace(string(node.Language(src))))
			if diagramLanguages[lang] {
				var cb strings.Builder
				lines := node.Lines()
				for i := 0; i < lines.Len(); i++ {
					seg := lines.At(i)
					cb.Write(seg.Value(src))
				}
				code := cb.String()
				if reDiagramHTMLTag.MatchString(code) ||
					reHTMLStart.MatchString(code) ||
					reDiagramClick.MatchString(code) ||
					rePlantUMLInclude.MatchString(code) ||
					rePlantUMLLoadJSON.MatchString(code) ||
					reDiagramURL.MatchString(code) ||
					reDiagramURL.MatchString(html.UnescapeString(code)) ||
					reDiagramProtoRelQuoted.MatchString(code) ||
					hasUnblockedDiagramJSONResource(code) {
					verifyErr = errors.New("export security invariant failed: unsafe construct in diagram block")
					return ast.WalkStop, nil
				}
				if jsonDiagramLanguages[lang] {
					if err := verifySanitizedDiagramJSON(code); err != nil {
						verifyErr = err
						return ast.WalkStop, nil
					}
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return verifyErr
}

type safeSerializer struct {
	src        []byte
	stageMedia func(string) (string, bool)
}

func (s *safeSerializer) renderBlocks(parent ast.Node) string {
	var blocks []string
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		if rendered := s.renderBlock(child); rendered != "" {
			blocks = append(blocks, rendered)
		}
	}
	return strings.Join(blocks, "\n\n") + "\n"
}

func (s *safeSerializer) renderBlock(n ast.Node) string {
	switch node := n.(type) {
	case *ast.Heading:
		return strings.Repeat("#", node.Level) + " " + strings.TrimSpace(s.renderInlines(node))

	case *ast.Paragraph:
		return s.renderInlines(node)

	case *ast.TextBlock:
		return s.renderInlines(node)

	case *ast.ThematicBreak:
		return "---"

	case *ast.HTMLBlock:
		return "[blocked-html]"

	case *ast.Blockquote:
		inner := strings.TrimRight(s.renderBlocks(node), "\n")
		lines := strings.Split(inner, "\n")
		for i, line := range lines {
			if line == "" {
				lines[i] = ">"
			} else {
				lines[i] = "> " + line
			}
		}
		return strings.Join(lines, "\n")

	case *ast.List:
		var out []string
		num := node.Start
		if num <= 0 {
			num = 1
		}
		for item := node.FirstChild(); item != nil; item = item.NextSibling() {
			marker := "- "
			if node.IsOrdered() {
				marker = fmt.Sprintf("%d. ", num)
				num++
			}
			itemBody := strings.TrimRight(s.renderBlocks(item), "\n")
			lines := strings.Split(itemBody, "\n")
			indent := strings.Repeat(" ", len(marker))
			for i, line := range lines {
				if i == 0 {
					out = append(out, marker+line)
				} else if line == "" {
					out = append(out, "")
				} else {
					out = append(out, indent+line)
				}
			}
		}
		return strings.Join(out, "\n")

	case *ast.FencedCodeBlock:
		lang := strings.TrimSpace(string(node.Language(s.src)))
		if !reSafeLang.MatchString(lang) {
			lang = ""
		}
		code := s.collectLines(node)
		lowerLang := strings.ToLower(lang)
		if diagramLanguages[lowerLang] {
			code = scrubDiagramCode(lowerLang, code)
		}
		if lowerLang == "svg" || lowerLang == "html" {
			// Demote raw svg/html fenced blocks to plain code so documd never loads local SVG paths or renders raw HTML.
			lang = ""
		}
		return formatFencedCode(lang, code)

	case *ast.CodeBlock:
		code := s.collectLines(node)
		return formatFencedCode("", code)

	case *extast.Table:
		return s.renderTable(node)

	default:
		if n.HasChildren() {
			return strings.TrimRight(s.renderBlocks(n), "\n")
		}
		return ""
	}
}

func (s *safeSerializer) renderTable(tbl *extast.Table) string {
	var rows []string
	colCount := 0
	for r := tbl.FirstChild(); r != nil; r = r.NextSibling() {
		var cells []string
		for c := r.FirstChild(); c != nil; c = c.NextSibling() {
			cellText := strings.ReplaceAll(strings.TrimSpace(s.renderInlines(c)), "\n", " ")
			cellText = strings.ReplaceAll(cellText, "|", "\\|")
			cells = append(cells, cellText)
		}
		if len(cells) > colCount {
			colCount = len(cells)
		}
		rows = append(rows, "| "+strings.Join(cells, " | ")+" |")
		if _, isHeader := r.(*extast.TableHeader); isHeader {
			seps := make([]string, len(cells))
			for i := range cells {
				align := extast.AlignNone
				if i < len(tbl.Alignments) {
					align = tbl.Alignments[i]
				}
				switch align {
				case extast.AlignLeft:
					seps[i] = ":---"
				case extast.AlignRight:
					seps[i] = "---:"
				case extast.AlignCenter:
					seps[i] = ":---:"
				default:
					seps[i] = "---"
				}
			}
			rows = append(rows, "| "+strings.Join(seps, " | ")+" |")
		}
	}
	return strings.Join(rows, "\n")
}

func (s *safeSerializer) collectLines(n ast.Node) string {
	var b strings.Builder
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(s.src))
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatFencedCode(lang, code string) string {
	maxTicks := 2
	for _, m := range reBacktickRun.FindAllString(code, -1) {
		if len(m) > maxTicks {
			maxTicks = len(m)
		}
	}
	fence := strings.Repeat("`", maxTicks+1)
	return fence + lang + "\n" + code + "\n" + fence
}

// scrubDiagramCode neutralizes HTML tags, click directives, PlantUML !include / %load_json,
// Graphviz image/href attributes, raw/entity-encoded/protocol-relative URLs, and Vega/Canvas
// JSON resource-loading fields ("url", "file", "src", etc., including \uXXXX escapes)
// while keeping valid Mermaid arrows (--> / <-- / <-->) and inline-data charts intact.
func scrubDiagramCode(lang, code string) string {
	out := code
	if jsonDiagramLanguages[lang] {
		var parsed any
		if err := json.Unmarshal([]byte(out), &parsed); err == nil {
			sanitized := scrubDiagramJSONValue(parsed)
			if b, err := json.MarshalIndent(sanitized, "", "  "); err == nil {
				out = string(b)
			}
		}
	}
	out = reDiagramClick.ReplaceAllString(out, "")
	out = rePlantUMLInclude.ReplaceAllString(out, "")
	out = rePlantUMLLoadJSON.ReplaceAllString(out, "")
	if lang == "dot" || lang == "graphviz" || lang == "gv" {
		out = reGraphvizResourceAttr.ReplaceAllString(out, "")
	}
	out = reDiagramLTEntity.ReplaceAllString(out, "blocked-lt")
	out = reDiagramHTMLTag.ReplaceAllString(out, "blocked-html")
	out = reHTMLStart.ReplaceAllString(out, "blocked-$1")
	out = reDiagramJSONResField.ReplaceAllStringFunc(out, func(m string) string {
		sub := reDiagramJSONResField.FindStringSubmatch(m)
		if len(sub) >= 2 {
			return sub[1] + `""`
		}
		return m
	})
	out = reDiagramProtoRelQuoted.ReplaceAllString(out, `$1#blocked$2`)
	out = reDiagramURL.ReplaceAllString(out, "#blocked")
	out = reNonWSToken.ReplaceAllStringFunc(out, func(tok string) string {
		if strings.ContainsRune(tok, '&') && reDiagramURL.MatchString(html.UnescapeString(tok)) {
			return "#blocked"
		}
		return tok
	})
	return out
}

func scrubDiagramJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		res := make(map[string]any, len(x))
		strippedURL := false
		for k, val := range x {
			kl := strings.ToLower(strings.TrimSpace(k))
			if blockedDiagramJSONKeys[kl] {
				if kl == "url" {
					strippedURL = true
				}
				continue
			}
			res[k] = scrubDiagramJSONValue(val)
		}
		if strippedURL {
			if _, hasValues := res["values"]; !hasValues {
				res["values"] = []any{}
			}
		}
		return res
	case []any:
		res := make([]any, len(x))
		for i, elem := range x {
			res[i] = scrubDiagramJSONValue(elem)
		}
		return res
	case string:
		s := reDiagramLTEntity.ReplaceAllString(x, "blocked-lt")
		s = reDiagramHTMLTag.ReplaceAllString(s, "blocked-html")
		s = reHTMLStart.ReplaceAllString(s, "blocked-$1")
		s = reDiagramURL.ReplaceAllString(s, "#blocked")
		if strings.HasPrefix(strings.TrimSpace(s), "//") {
			s = "#blocked"
		}
		return s
	default:
		return v
	}
}

func hasUnblockedDiagramJSONResource(code string) bool {
	for _, sub := range reDiagramJSONResField.FindAllStringSubmatch(code, -1) {
		val := sub[2]
		if val == "" {
			val = sub[3]
		}
		if strings.TrimSpace(val) != "#blocked" && strings.TrimSpace(val) != "" {
			return true
		}
	}
	return false
}

func verifySanitizedDiagramJSON(code string) error {
	var parsed any
	if err := json.Unmarshal([]byte(code), &parsed); err != nil {
		return nil
	}
	var walk func(any) error
	walk = func(v any) error {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if blockedDiagramJSONKeys[strings.ToLower(strings.TrimSpace(k))] {
					return fmt.Errorf("export security invariant failed: forbidden JSON resource key %q", k)
				}
				if err := walk(val); err != nil {
					return err
				}
			}
		case []any:
			for _, elem := range x {
				if err := walk(elem); err != nil {
					return err
				}
			}
		case string:
			if strings.HasPrefix(strings.TrimSpace(x), "//") {
				return errors.New("export security invariant failed: protocol-relative URL in JSON diagram")
			}
		}
		return nil
	}
	return walk(parsed)
}

type inlinePlaceholder struct {
	token string
	value string
}

type inlinePlaceholders struct {
	items []inlinePlaceholder
}

func (p *inlinePlaceholders) add(kind, val string) string {
	tok := fmt.Sprintf("\x1eCLEE%s%d\x1f", kind, len(p.items))
	p.items = append(p.items, inlinePlaceholder{token: tok, value: val})
	return tok
}

func (p *inlinePlaceholders) restore(s string) string {
	out := s
	for i := len(p.items) - 1; i >= 0; i-- {
		out = strings.ReplaceAll(out, p.items[i].token, p.items[i].value)
	}
	return out
}

func (s *safeSerializer) renderInlines(parent ast.Node) string {
	ph := &inlinePlaceholders{}
	var b strings.Builder
	s.writeChildren(&b, parent, ph)
	return ph.restore(sanitizeAssembledInlines(b.String()))
}

func (s *safeSerializer) writeChildren(b *strings.Builder, parent ast.Node, ph *inlinePlaceholders) {
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		s.writeInline(b, child, ph)
	}
}

// sanitizeAssembledInlines runs AFTER sibling AST text nodes are concatenated into a single
// block string (with code spans, task checkboxes, verified staged images, and safe links
// protected as unforgeable placeholders), structurally blocking second-order HTML tags,
// reference definitions ([label]: ...), unapproved images (![...]), and entity-obfuscated URLs.
func sanitizeAssembledInlines(assembled string) string {
	out := reHTMLStart.ReplaceAllString(assembled, "&lt;$1")
	// Prevent escaped-bang + safe link (`\![x](https://...)`) from turning into an image in pass 2.
	out = strings.ReplaceAll(out, "!\x1eCLEELINK", "&#33;\x1eCLEELINK")
	// Prevent any literal `![` (e.g. `![steal][relref]`) from ever parsing as a second-order image.
	out = strings.ReplaceAll(out, "![", "&#33;&#91;")
	// Prevent any line-start `[` from ever parsing as a CommonMark link reference definition.
	out = reLineStartBracket.ReplaceAllString(out, "$1&#91;")
	// Scrub raw blocked URLs.
	out = reDiagramURL.ReplaceAllStringFunc(out, func(u string) string {
		if isSafeExternalURL(u) {
			return u
		}
		return "[blocked-url]"
	})
	// Scrub HTML-entity-obfuscated blocked URLs (e.g. `http&#58;//127.0.0.1/...`).
	out = reNonWSToken.ReplaceAllStringFunc(out, func(tok string) string {
		if !strings.ContainsRune(tok, '&') || strings.ContainsRune(tok, '\x1e') {
			return tok
		}
		unescaped := html.UnescapeString(tok)
		urls := reDiagramURL.FindAllString(unescaped, -1)
		if len(urls) == 0 {
			return tok
		}
		for _, u := range urls {
			if !isSafeExternalURL(u) {
				return "[blocked-url]"
			}
		}
		return tok
	})
	return out
}

func (s *safeSerializer) writeInline(b *strings.Builder, n ast.Node, ph *inlinePlaceholders) {
	switch node := n.(type) {
	case *ast.Text:
		b.Write(node.Segment.Value(s.src))
		if node.HardLineBreak() {
			b.WriteString("  \n")
		} else if node.SoftLineBreak() {
			b.WriteByte('\n')
		}

	case *ast.String:
		b.Write(node.Value)

	case *ast.RawHTML:
		b.WriteString("(blocked-html)")

	case *ast.Emphasis:
		marker := "*"
		if node.Level == 2 {
			marker = "**"
		}
		b.WriteString(marker)
		s.writeChildren(b, node, ph)
		b.WriteString(marker)

	case *extast.Strikethrough:
		b.WriteString("~~")
		s.writeChildren(b, node, ph)
		b.WriteString("~~")

	case *extast.TaskCheckBox:
		if node.IsChecked {
			b.WriteString(ph.add("CHK", "[x] "))
		} else {
			b.WriteString(ph.add("CHK", "[ ] "))
		}

	case *ast.CodeSpan:
		var raw bytes.Buffer
		for c := node.FirstChild(); c != nil; c = c.NextSibling() {
			if t, ok := c.(*ast.Text); ok {
				raw.Write(t.Segment.Value(s.src))
				if t.SoftLineBreak() || t.HardLineBreak() {
					raw.WriteByte(' ')
				}
			}
		}
		code := raw.String()
		maxTicks := 0
		for _, m := range reBacktickRun.FindAllString(code, -1) {
			if len(m) > maxTicks {
				maxTicks = len(m)
			}
		}
		delim := strings.Repeat("`", maxTicks+1)
		needSpace := strings.HasPrefix(code, "`") || strings.HasSuffix(code, "`") ||
			(strings.HasPrefix(code, " ") && strings.HasSuffix(code, " ") && strings.TrimSpace(code) != "")
		var cb strings.Builder
		cb.WriteString(delim)
		if needSpace {
			cb.WriteByte(' ')
			cb.WriteString(code)
			cb.WriteByte(' ')
		} else {
			cb.WriteString(code)
		}
		cb.WriteString(delim)
		b.WriteString(ph.add("CODE", cb.String()))

	case *ast.Image:
		alt := sanitizeAlt(s.renderPlainText(node))
		dest := string(node.Destination)
		if rel, ok := s.stageMedia(dest); ok {
			b.WriteString(ph.add("IMG", "!["+alt+"]("+rel+")"))
			return
		}
		// Never emit empty string (which could promote a following line into a refdef)
		// and never emit square brackets around alt (which could combine with trailing `: url`).
		if alt != "" {
			b.WriteString("(blocked-image: ")
			b.WriteString(alt)
			b.WriteByte(')')
		} else {
			b.WriteString("(blocked-image)")
		}

	case *ast.Link:
		var lb strings.Builder
		s.writeChildren(&lb, node, ph)
		label := sanitizeAssembledInlines(lb.String())
		dest := strings.TrimSpace(string(node.Destination))
		decodedDest := strings.TrimSpace(html.UnescapeString(dest))
		if !strings.ContainsAny(dest, " \t\r\n()<>") &&
			((strings.HasPrefix(dest, "#") && strings.HasPrefix(decodedDest, "#")) ||
				(isSafeExternalURL(dest) && isSafeExternalURL(decodedDest))) {
			b.WriteString(ph.add("LINK", "["+label+"]("+dest+")"))
			return
		}
		// Blocked link destination -> keep non-empty safe label text only
		if strings.TrimSpace(label) == "" {
			b.WriteString("(blocked-link)")
		} else {
			b.WriteString(label)
		}

	case *ast.AutoLink:
		rawURL := strings.TrimSpace(string(node.URL(s.src)))
		decodedURL := strings.TrimSpace(html.UnescapeString(rawURL))
		if !strings.ContainsAny(rawURL, " \t\r\n()<>") && isSafeExternalURL(rawURL) && isSafeExternalURL(decodedURL) {
			b.WriteString(ph.add("LINK", "["+rawURL+"]("+rawURL+")"))
		} else {
			b.WriteString("(blocked-url)")
		}

	default:
		if n.HasChildren() {
			s.writeChildren(b, n, ph)
		}
	}
}

func (s *safeSerializer) renderPlainText(parent ast.Node) string {
	var b strings.Builder
	_ = ast.Walk(parent, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Text:
			b.Write(node.Segment.Value(s.src))
		case *ast.String:
			b.Write(node.Value)
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

func sanitizeAlt(s string) string {
	s = strings.ReplaceAll(s, "[", "(")
	s = strings.ReplaceAll(s, "]", ")")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func isSafeExternalURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" ||
		host == "localhost" ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".ts.net") ||
		strings.HasSuffix(host, ".home.arpa") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return false
		}
	}
	if looksLikeNumericOrObscuredIP(host) {
		return false
	}
	if !strings.Contains(host, ".") {
		return false
	}
	return true
}

func looksLikeNumericOrObscuredIP(host string) bool {
	labels := strings.Split(host, ".")
	if len(labels) == 0 || len(labels) > 4 {
		return false
	}
	allNumeric := true
	for _, lbl := range labels {
		if lbl == "" {
			return true
		}
		if _, err := strconv.ParseUint(lbl, 0, 64); err != nil {
			allNumeric = false
			break
		}
	}
	if !allNumeric {
		return false
	}
	if len(labels) != 4 {
		return true
	}
	for _, lbl := range labels {
		if strings.HasPrefix(lbl, "0x") || strings.HasPrefix(lbl, "0X") || (len(lbl) > 1 && strings.HasPrefix(lbl, "0")) {
			return true
		}
	}
	return false
}

func isBlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if ip4[0] == 0 {
			return true
		}
	}
	return false
}

func (w *Worker) Available() bool {
	return w.resolveBin() != ""
}

func (w *Worker) resolveBin() string {
	if w.BinPath != "" {
		if st, err := os.Stat(w.BinPath); err == nil && !st.IsDir() {
			return w.BinPath
		}
		return ""
	}
	if p, err := exec.LookPath("documd"); err == nil {
		return p
	}
	return ""
}
