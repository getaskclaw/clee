package autopub

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	// Matches absolute/home and relative Markdown file paths (including Unicode/CJK names)
	reMDPathAbs = regexp.MustCompile(`(?:file://)?((?:/|~/)[\p{L}\p{N}_.\-/]+\.[mM][dD])`)
	reMDPathRel = regexp.MustCompile(`(?:^|[\s"'` + "`" + `(\[:：=])([\p{L}\p{N}_.\-/]+\.[mM][dD])`)
)

// HandleHookStdin parses agy, hermes, and claude lifecycle hook payloads from r,
// enqueues candidate .md paths in < 3ms, and never blocks or fails the caller.
func HandleHookStdin(r io.Reader, spoolDir, hostOverride string) int {
	raw, err := io.ReadAll(io.LimitReader(r, 2<<20))
	if err != nil || len(raw) == 0 {
		return 0
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return 0
	}

	host := strings.TrimSpace(hostOverride)
	if host == "" {
		host = DetectHost()
	}

	eventCamel := strVal(doc["hookEventName"])
	eventSnake := strVal(doc["hook_event_name"])
	event := eventCamel
	if event == "" {
		event = eventSnake
	}
	cwd := strVal(doc["cwd"])
	var roots []string
	if cwd != "" {
		roots = append(roots, cwd)
	}
	if ws, ok := doc["workspacePaths"].([]any); ok {
		for _, w := range ws {
			if s := strVal(w); s != "" {
				roots = append(roots, s)
			}
		}
	}

	origin := detectHookOrigin(doc, eventCamel, host)
	seen := map[string]SpoolItem{}
	add := func(rawPath string, src SourceKind, mentioned, flushNow bool, maxAge time.Duration) {
		abs, modTime := resolveCandidateMD(rawPath, roots)
		if abs == "" {
			return
		}
		if maxAge > 0 && time.Since(modTime) > maxAge {
			return
		}
		cur, ok := seen[abs]
		if !ok {
			seen[abs] = SpoolItem{
				Path:             abs,
				Origin:           origin,
				Source:           src,
				MentionedInReply: mentioned,
				FlushNow:         flushNow,
			}
			return
		}
		if mentioned {
			cur.MentionedInReply = true
		}
		if src == SourceHookReply {
			cur.Source = SourceHookReply
		}
		if flushNow {
			cur.FlushNow = true
		}
		seen[abs] = cur
	}

	switch event {
	// 1. Write-time tool hooks: agy PostToolUse, hermes post_tool_call, claude PostToolUse
	//    NEVER scrape extra["result"] (command stdout) so ls/find/cat cannot enqueue read-only docs.
	case "PostToolUse", "post_tool_call":
		emitDirect := func(p string) { add(p, SourceHookWrite, false, false, 0) }
		emitShell := func(p string) { add(p, SourceHookWrite, false, false, 2*time.Minute) }
		// agy dialect: toolCall.{name, args}
		if tc, ok := doc["toolCall"].(map[string]any); ok {
			if args, ok := tc["args"].(map[string]any); ok {
				extractToolArgs(args, emitDirect, emitShell)
			}
		}
		// hermes / claude dialect: tool_input
		if ti, ok := doc["tool_input"].(map[string]any); ok {
			extractToolArgs(ti, emitDirect, emitShell)
		}

	// 2. Delivery-time hooks: agy Stop, claude Stop, hermes post_llm_call / on_session_end
	case "Stop", "on_session_end", "post_llm_call":
		// All delivery-time events flush immediately without waiting for silence debounce
		flushNow := true
		// Extract .md paths ONLY from the last assistant final reply line in transcript JSONL
		// (ignoring user prompts, read_file/run_command outputs, and thinking blocks).
		tp := strVal(doc["transcriptPath"])
		if tp == "" {
			tp = strVal(doc["transcript_path"])
		}
		if tp != "" {
			if reply := readLastAssistantText(tp); reply != "" {
				extractPathsFromText(reply, func(p string) { add(p, SourceHookReply, true, flushNow, 30*time.Minute) })
			}
		}
		// agy formal top-level artifacts modified in the last 3 minutes
		if artDir := strVal(doc["artifactDirectoryPath"]); artDir != "" {
			if entries, err := os.ReadDir(artDir); err == nil {
				for _, e := range entries {
					if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
						continue
					}
					if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) <= 3*time.Minute {
						add(filepath.Join(artDir, e.Name()), SourceHookReply, true, flushNow, 0)
					}
				}
			}
		}
		// hermes post_llm_call passes `assistant_response` inside `extra`
		if extra, ok := doc["extra"].(map[string]any); ok {
			for _, key := range []string{"assistant_response", "final_response", "response", "content", "output", "message", "text"} {
				if txt := strVal(extra[key]); txt != "" {
					extractPathsFromText(txt, func(p string) { add(p, SourceHookReply, true, flushNow, 30*time.Minute) })
				}
			}
		}
	}

	count := 0
	for _, item := range seen {
		if Enqueue(spoolDir, item) == nil {
			count++
		}
	}

	// On Stop / on_session_end, promote any already-spooled items from earlier tool calls to FlushNow
	// even when the final event payload itself carried no paths (e.g. Hermes on_session_end metadata).
	promoted := 0
	if event == "Stop" || event == "on_session_end" {
		promoted = PromoteSpoolFlushNow(spoolDir)
	}
	if count > 0 || promoted > 0 {
		TriggerBackgroundFlush(spoolDir)
	}
	return count
}

func detectHookOrigin(doc map[string]any, eventCamel, host string) string {
	if prof := strVal(doc["profile"]); prof != "" {
		return "agent:hermes-" + prof + "@" + host
	}
	if _, hasHermes := doc["extra"]; hasHermes && strVal(doc["hook_event_name"]) != "" {
		return "agent:hermes@" + host
	}
	if eventCamel != "" {
		return "agent:agy@" + host
	}
	if strVal(doc["hook_event_name"]) != "" {
		return "agent:claude@" + host
	}
	return "agent:hook@" + host
}

func extractToolArgs(args map[string]any, emitDirect, emitShell func(string)) {
	for _, key := range []string{"Path", "path", "file_path", "FilePath", "TargetFile", "target_file", "filename"} {
		if v := strVal(args[key]); v != "" {
			emitDirect(v)
		}
	}
	for _, key := range []string{"CommandLine", "command", "cmd", "code", "patch", "input"} {
		if v := strVal(args[key]); v != "" {
			extractPathsFromText(v, emitShell)
		}
	}
}

func extractPathsFromText(text string, emit func(string)) {
	if text == "" {
		return
	}
	for _, m := range reMDPathAbs.FindAllStringSubmatch(text, 64) {
		if len(m) >= 2 && m[1] != "" {
			emit(m[1])
		}
	}
	for _, m := range reMDPathRel.FindAllStringSubmatch(text, 64) {
		if len(m) >= 2 && m[1] != "" {
			emit(m[1])
		}
	}
}

func resolveCandidateMD(raw string, roots []string) (string, time.Time) {
	p := strings.TrimSpace(strings.TrimPrefix(raw, "file://"))
	p = strings.Trim(p, `"'`+"`()[]<>,;:")
	if p == "" || !strings.EqualFold(filepath.Ext(p), ".md") {
		return "", time.Time{}
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			p = filepath.Join(home, p[2:])
		}
	}
	if filepath.IsAbs(p) {
		clean := filepath.Clean(p)
		if fi, err := os.Stat(clean); err == nil && fi.Mode().IsRegular() {
			return clean, fi.ModTime()
		}
		return "", time.Time{}
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		cand := filepath.Clean(filepath.Join(root, p))
		if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() {
			return cand, fi.ModTime()
		}
	}
	return "", time.Time{}
}

// readLastAssistantText reads the tail of a JSONL transcript (agy or claude format) and
// returns ONLY the final assistant/model reply text — never user prompts, tool call args,
// tool outputs, or thinking blocks.
func readLastAssistantText(path string) string {
	tail := readTail(path, 512<<10)
	if tail == "" {
		return ""
	}
	lines := strings.Split(tail, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil || obj == nil {
			continue
		}
		// 1. agy transcript.jsonl: {"type":"PLANNER_RESPONSE","source":"MODEL","content":"..."}
		if strVal(obj["type"]) == "PLANNER_RESPONSE" {
			if txt := strVal(obj["content"]); txt != "" {
				return txt
			}
			continue
		}
		// 2. claude transcript.jsonl: {"type":"assistant","message":{"role":"assistant","content":[...]}}
		//    or flat {"role":"assistant","content":...}
		if strVal(obj["type"]) == "assistant" || strVal(obj["role"]) == "assistant" {
			if msg, ok := obj["message"].(map[string]any); ok {
				if txt := extractAssistantContent(msg["content"]); txt != "" {
					return txt
				}
			}
			if txt := extractAssistantContent(obj["content"]); txt != "" {
				return txt
			}
		}
	}
	return ""
}

func extractAssistantContent(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	blocks, ok := v.([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, rawBlk := range blocks {
		blk, ok := rawBlk.(map[string]any)
		if !ok {
			continue
		}
		// Strictly accept only "text" blocks (skip "thinking", "tool_use", "tool_result")
		if strVal(blk["type"]) != "text" {
			continue
		}
		if t := strVal(blk["text"]); t != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(t)
		}
	}
	return strings.TrimSpace(sb.String())
}

func readTail(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return ""
	}
	offset := fi.Size() - maxBytes
	if offset < 0 {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return ""
	}
	return string(b)
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}
