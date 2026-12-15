package cjk

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	reCodeFence  = regexp.MustCompile("(?m)^```[^\\n]*$")
	reMDLink     = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]+\)`)
	reWikiLink   = regexp.MustCompile(`\[\[([^\]|]+)(?:\|([^\]]+))?\]\]`)
	reMDInline   = regexp.MustCompile(`[*~` + "`" + `]+`)
	reHeadingPfx = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	reMultiSpace = regexp.MustCompile(`\s+`)
)

// IsCJK reports whether r is a Han/Hiragana/Katakana/Hangul ideograph or syllable
// that should be space-isolated for SQLite FTS5 unicode61 tokenization.
func IsCJK(r rune) bool {
	return (r >= 0x3400 && r <= 0x4DBF) || // CJK Unified Ideographs Extension A
		(r >= 0x4E00 && r <= 0x9FFF) || // CJK Unified Ideographs
		(r >= 0xF900 && r <= 0xFAFF) || // CJK Compatibility Ideographs
		(r >= 0x3040 && r <= 0x30FF) || // Hiragana & Katakana
		(r >= 0xAC00 && r <= 0xD7AF) || // Hangul Syllables
		(r >= 0x20000 && r <= 0x2FA1F) // CJK Extensions B–F & Compatibility Supplement
}

// StripMarkdownLight removes common inline Markdown wrappers so formatted terms
// such as "**知识**库" or "`SQLite`架构" remain contiguous for CJK FTS5 indexing.
func StripMarkdownLight(md string) string {
	s := reCodeFence.ReplaceAllString(md, " ")
	s = reWikiLink.ReplaceAllStringFunc(s, func(m string) string {
		sub := reWikiLink.FindStringSubmatch(m)
		if len(sub) >= 3 && sub[2] != "" {
			return sub[1] + " " + sub[2]
		}
		if len(sub) >= 2 {
			return sub[1]
		}
		return m
	})
	s = reMDLink.ReplaceAllString(s, "$1")
	s = reHeadingPfx.ReplaceAllString(s, "")
	s = reMDInline.ReplaceAllString(s, "")
	return s
}

// Space inserts single spaces around every CJK character so SQLite FTS5's
// built-in unicode61 tokenizer indexes each CJK character as an exact token
// while preserving contiguous ASCII/Latin words (CJK-spaced FTS5 pattern).
func Space(text string) string {
	var b strings.Builder
	b.Grow(len(text) + len(text)/2)
	for _, r := range text {
		if IsCJK(r) {
			b.WriteByte(' ')
			b.WriteRune(r)
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(b.String(), " "))
}

// IndexText prepares Markdown text for contentless CJK-spaced FTS5 indexing.
func IndexText(md string) string {
	return Space(StripMarkdownLight(md))
}

// BuildFTSQuery converts a raw user query into a safe SQLite FTS5 MATCH expression.
// Any whitespace-delimited term containing CJK characters becomes a quoted adjacent
// phrase of spaced tokens (e.g. "SQLite架构" -> `"SQLite 架 构"`, "知识" -> `"知 识"`),
// giving 100% precision on 1/2/3/N-char Chinese queries with zero FTS syntax injection.
func BuildFTSQuery(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	parts := make([]string, 0, len(fields))
	for _, seg := range fields {
		hasCJK := false
		for _, r := range seg {
			if IsCJK(r) {
				hasCJK = true
				break
			}
		}
		if hasCJK {
			tokens := extractTokens(seg)
			if len(tokens) > 0 {
				parts = append(parts, `"`+strings.Join(tokens, " ")+`"`)
			}
			continue
		}
		// Keep pure ASCII/Latin terms quoted so punctuation like "docu.md" or
		// FTS keywords ("NOT", "OR", "NEAR", "-") never cause FTS5 syntax errors.
		clean := strings.ReplaceAll(seg, `"`, `""`)
		clean = strings.TrimSpace(clean)
		if clean != "" {
			parts = append(parts, `"`+clean+`"`)
		}
	}
	return strings.Join(parts, " ")
}

func extractTokens(seg string) []string {
	var tokens []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 {
			tokens = append(tokens, buf.String())
			buf.Reset()
		}
	}
	for _, r := range seg {
		switch {
		case IsCJK(r):
			flush()
			tokens = append(tokens, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			buf.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return tokens
}

// Snippet extracts a clean unspaced plain-text preview centered around the first
// matched query term in body.
func Snippet(body, query string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 140
	}
	plain := strings.TrimSpace(reMultiSpace.ReplaceAllString(StripMarkdownLight(body), " "))
	runes := []rune(plain)
	if len(runes) == 0 {
		return ""
	}

	lowerPlain := strings.ToLower(plain)
	matchByte := -1
	for _, term := range strings.Fields(query) {
		lt := strings.ToLower(term)
		if lt == "" {
			continue
		}
		if idx := strings.Index(lowerPlain, lt); idx >= 0 {
			matchByte = idx
			break
		}
	}

	if len(runes) <= maxRunes {
		return plain
	}

	startRune := 0
	if matchByte > 0 {
		matchRune := len([]rune(lowerPlain[:matchByte]))
		startRune = matchRune - maxRunes/3
		if startRune < 0 {
			startRune = 0
		}
	}
	endRune := startRune + maxRunes
	if endRune > len(runes) {
		endRune = len(runes)
		startRune = endRune - maxRunes
		if startRune < 0 {
			startRune = 0
		}
	}

	out := string(runes[startRune:endRune])
	if startRune > 0 {
		out = "…" + out
	}
	if endRune < len(runes) {
		out += "…"
	}
	return out
}
