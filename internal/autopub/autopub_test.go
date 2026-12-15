package autopub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func sampleReportMD() string {
	return `# 分布式查询延迟与误报率数学验证报告（2026-12-15）

> **核心结论**：四套独立可证伪统计模型全部收敛到同一结论，异常延迟集中在索引回源阶段。

## 一、模型与假设
- 零假设与备择假设边界清晰
- 数据覆盖 2026-06-06 至 2026-12-15
- 覆盖 25 个边缘节点与 61 条高负载测试队列

| 模型 | 结论 | 置信区间 |
|---|---|---|
| 阴性对照 | 误报占比 95.8%–98.3% | >= 90.0% |
| 马尔可夫链 | 56/61 队列收敛至基线 | p < 0.01 |

## 二、后续行动建议
1. 补齐 5 台下游节点台账映射
2. 默认开启抗抖动与跨节点速率质控开关
3. 核查 worker-0078 持续驻留记录
`
}

func ordinaryNonReportMD() string {
	return `# Project Meeting Scratchpad

Welcome to the Tuesday sync pad for everyday logistics.

## Attendees
- Alice
- Bob
- Charlie
- David

## Parking Lot
- Check office coffee beans delivery
- Reserve conference room B for Thursday
- Confirm projector cable adapter availability
- Order extra whiteboard markers for floor 3
- Send calendar invite for lunch outing next week
`
}

func TestSmartFilterReportsAndVetoes(t *testing.T) {
	baseDir, err := os.MkdirTemp(".", "autopub-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(baseDir)
	absBase, _ := filepath.Abs(baseDir)

	write := func(rel, content string) string {
		p := filepath.Join(absBase, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Real deliverable reports -> ALLOW with high score in both hook & watch modes
	rep1 := write("reports/service_latency_verification_20261215.md", sampleReportMD())
	d1 := Evaluate(rep1, FilterOptions{Source: SourceHookReply, MentionedInReply: true})
	if !d1.Allow || d1.Score < 6 {
		t.Fatalf("expected high-score allow for verification report, got %+v", d1)
	}
	d1w := Evaluate(rep1, FilterOptions{Source: SourceWatch})
	if !d1w.Allow || d1w.Score < 4 {
		t.Fatalf("expected watch allow for verification report, got %+v", d1w)
	}

	rep2 := write("incidents/POSTMORTEM-AND-PROMPTS-2026-12-15.md", sampleReportMD())
	d2 := Evaluate(rep2, FilterOptions{Source: SourceWatch})
	if !d2.Allow {
		t.Fatalf("expected allow for POSTMORTEM report, got %+v", d2)
	}

	// 2. P0-2: Ordinary 0-signal .md mentioned in reply MUST BE DENIED (never auto-ingested!)
	ord := write("misc/tuesday_pad.md", ordinaryNonReportMD())
	dOrd := Evaluate(ord, FilterOptions{Source: SourceHookReply, MentionedInReply: true})
	if dOrd.Allow {
		t.Fatalf("P0-2: expected DENY for 0-signal ordinary .md even when mentioned in reply, got %+v", dOrd)
	}

	// 3. Hard Vetoes: README, SKILL, AGENTS, tmp prefix, hidden dot-dirs (.codex/.cursor/.obsidian),
	//    secrets (even with clee: true!), clee: true inside blocked dirs/filenames, mirror loop, opt-out
	vetoCases := []struct {
		rel string
		md  string
	}{
		{"README.md", sampleReportMD()},
		{"README-zh.md", sampleReportMD()},
		{"CHANGELOG.md", sampleReportMD()},
		{"SKILL.md", sampleReportMD()},
		{"AGENTS.md", sampleReportMD()},
		{"HANDOFF.md", sampleReportMD()},
		{"tmp-hub-post-0914.md", sampleReportMD()},
		{"draft-analysis-20261215.md", sampleReportMD()},
		{"node_modules/pkg/audit_report_20261215.md", sampleReportMD()},
		{"skills/clee/report_20261215.md", sampleReportMD()},
		{"scratch/analysis_20261215.md", sampleReportMD()},
		{".codex/analysis_report_20261215.md", sampleReportMD()},
		{".cursor/rules/audit_report_20261215.md", sampleReportMD()},
		{".obsidian/workspace_report_20261215.md", sampleReportMD()},
		{"mqtt/optout_report_20261215.md", "---\nclee: false\n---\n\n" + sampleReportMD()},
		{"mqtt/mirror_loop_20261215.md", "---\nclee_id: doc-abc123\n---\n\n" + sampleReportMD()},
		{"mqtt/tiny_report_20261215.md", "# 报告\n太短"},
		// P0-1: clee: true MUST NOT bypass README / blocked dirs / secrets!
		{"node_modules/pkg/optin_bypass.md", "---\nclee: true\n---\n\n" + sampleReportMD()},
		{"README.md", "---\nclee: true\n---\n\n" + sampleReportMD()},
		{"scratch/optin_bypass.md", "---\nclee: true\n---\n\n" + sampleReportMD()},
		{"mqtt/secret_pem_report_20261215.md", "---\nclee: true\n---\n\n" + sampleReportMD() + "\n-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n"},
		{"reports/secret_sk_report_20261215.md", sampleReportMD() + "\nOPENAI_API_KEY=" + "sk-" + "proj-" + "1234567890abcdefghij123456\n"},
		{"reports/secret_ghp_report_20261215.md", sampleReportMD() + "\ntoken: " + "ghp" + "_1234567890abcdefghijklmnop\n"},
		{"mqtt/secret_dsn_report_20261215.md", sampleReportMD() + "\npostgres://admin:S3cr3tP4ssw0rd@db.internal:5432/prod\n"},
		{"mqtt/secret_clee_report_20261215.md", sampleReportMD() + "\nCLEE_AGENT_TOKEN=abcdef0123456789abcdef0123456789\n"},
	}
	for _, tc := range vetoCases {
		p := write(tc.rel, tc.md)
		dec := Evaluate(p, FilterOptions{Source: SourceHookReply, MentionedInReply: true})
		if dec.Allow {
			t.Fatalf("expected VETO for %s, got allow: %+v", tc.rel, dec)
		}
	}

	// 4. P0-1: Symlink pointing into /tmp or blocked dir MUST BE VETOED
	tmpTarget := filepath.Join(os.TempDir(), "clee-symlink-veto-20261215.md")
	_ = os.WriteFile(tmpTarget, []byte("---\nclee: true\n---\n\n"+sampleReportMD()), 0o600)
	defer os.Remove(tmpTarget)
	symTmp := filepath.Join(absBase, "mqtt", "sym_to_tmp_report_20261215.md")
	if err := os.Symlink(tmpTarget, symTmp); err != nil {
		t.Fatal(err)
	}
	if dec := Evaluate(symTmp, FilterOptions{Source: SourceHookReply, MentionedInReply: true}); dec.Allow {
		t.Fatalf("P0-1: symlink to /tmp bypassed veto: %+v", dec)
	}
	symHiddenTarget := write(".codex/hidden_report_20261215.md", sampleReportMD())
	symHidden := filepath.Join(absBase, "mqtt", "sym_to_hidden_report_20261215.md")
	if err := os.Symlink(symHiddenTarget, symHidden); err != nil {
		t.Fatal(err)
	}
	if dec := Evaluate(symHidden, FilterOptions{Source: SourceWatch}); dec.Allow {
		t.Fatalf("P0-1: symlink to .codex bypassed veto: %+v", dec)
	}

	// 5. Explicit clee: true opt-in on clean path overrides size/structure floor cleanly
	optIn := write("mqtt/short-note.md", "---\nclee: true\n---\n\n# 备忘\n短但明确入库")
	if dec := Evaluate(optIn, FilterOptions{Source: SourceWatch}); !dec.Allow {
		t.Fatalf("expected clee:true opt-in allow, got %+v", dec)
	}

	// 6. Nit-2: 4-backtick outer fence containing 3-backtick fake heading MUST NOT count as real heading
	nestedFence := write("mqtt/nested_fence_report_20261215.md",
		"````markdown\n```\n# Fake Heading Inside 4-Tick Fence\n## Fake H2\n```\n"+strings.Repeat("plain line inside fence\n", 30)+"````\n")
	if dec := Evaluate(nestedFence, FilterOptions{Source: SourceWatch}); dec.Allow {
		t.Fatalf("Nit-2: fake heading inside 4-backtick fence should be vetoed, got %+v", dec)
	}

	// 7. Git lineage (Hard Veto D) + P1-1 (.gitignore report MUST BE ALLOWED!)
	gitRepo := filepath.Join(absBase, "repo")
	if err := os.MkdirAll(gitRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(env []string, args ...string) {
		cmd := exec.Command("git", append([]string{"-C", gitRepo}, args...)...)
		cmd.Env = append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v %s", args, err, string(out))
		}
	}
	runGit(nil, "init")
	runGit(nil, "config", "user.email", "test@example.org")
	runGit(nil, "config", "user.name", "Test")
	write("repo/.gitignore", "reports/\n")
	oldDoc := write("repo/docs/old_architecture_report_20261201.md", "---\nclee: true\n---\n\n"+sampleReportMD())
	runGit(nil, "add", ".")
	oldDate := time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
	runGit([]string{"GIT_AUTHOR_DATE=" + oldDate, "GIT_COMMITTER_DATE=" + oldDate}, "commit", "-m", "old commit")

	// Pre-existing old committed repo doc MUST be rejected even with clee: true!
	decOld := Evaluate(oldDoc, FilterOptions{Source: SourceWatch, CheckGit: true})
	if decOld.Allow {
		t.Fatalf("expected git_clean_tracked veto for old committed doc, got %+v", decOld)
	}
	// Newly created untracked report inside same git repo MUST be allowed
	freshDoc := write("repo/analysis_report_20261215.md", sampleReportMD())
	if decFresh := Evaluate(freshDoc, FilterOptions{Source: SourceWatch, CheckGit: true}); !decFresh.Allow {
		t.Fatalf("expected fresh untracked report in git repo to be allowed, got %+v", decFresh)
	}
	// P1-1: Newly created report inside .gitignore directory (`reports/`) MUST be allowed!
	ignoredDoc := write("repo/reports/ignored_verification_report_20261215.md", sampleReportMD())
	if decIgn := Evaluate(ignoredDoc, FilterOptions{Source: SourceWatch, CheckGit: true}); !decIgn.Allow {
		t.Fatalf("P1-1: expected .gitignore report to be allowed, got %+v", decIgn)
	}
}

func TestHookDialectsTranscriptAndHermesContracts(t *testing.T) {
	baseDir, err := os.MkdirTemp(".", "autopub-hook-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(baseDir)
	absBase, _ := filepath.Abs(baseDir)
	spoolDir := filepath.Join(absBase, "spool")

	repPath := filepath.Join(absBase, "service_verification_report_20261215.md")
	readOnlyPath := filepath.Join(absBase, "readonly_audit_20261215.md")
	thinkingPath := filepath.Join(absBase, "thinking_audit_20261215.md")
	oldShellPath := filepath.Join(absBase, "old_shell_report_20250101.md")
	for _, p := range []string{repPath, readOnlyPath, thinkingPath, oldShellPath} {
		if err := os.WriteFile(p, []byte(sampleReportMD()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(oldShellPath, oldTime, oldTime)

	// P0-2: post_tool_call MUST ignore extra["result"] (stdout) AND shell commands referencing >2m old files
	stdoutLeakPayload, _ := json.Marshal(map[string]any{
		"hook_event_name": "post_tool_call",
		"cwd":             absBase,
		"tool_name":       "terminal",
		"tool_input":      map[string]any{"command": "cat " + oldShellPath},
		"extra":           map[string]any{"result": "found file: " + readOnlyPath},
	})
	if n := HandleHookStdin(bytes.NewReader(stdoutLeakPayload), spoolDir, "node-a"); n != 0 {
		t.Fatalf("P0-2: expected 0 enqueued from shell stdout/old file, got %d", n)
	}

	// P0-2: transcript.jsonl MUST ONLY parse the last assistant PLANNER_RESPONSE content,
	// ignoring USER_INPUT, GENERIC read_file tool outputs, and thinking blocks!
	transcriptPath := filepath.Join(absBase, "transcript.jsonl")
	transcriptLines := []map[string]any{
		{"type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "请帮我看看 " + readOnlyPath},
		{"type": "GENERIC", "source": "MODEL", "content": "Showing file " + readOnlyPath},
		{
			"type":     "PLANNER_RESPONSE",
			"source":   "MODEL",
			"thinking": "Maybe mention " + thinkingPath + " internally",
			"content":  "验证已完成，详见报告 " + repPath,
		},
	}
	var tb bytes.Buffer
	for _, ln := range transcriptLines {
		b, _ := json.Marshal(ln)
		tb.Write(b)
		tb.WriteByte('\n')
	}
	if err := os.WriteFile(transcriptPath, tb.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	agyStopPayload, _ := json.Marshal(map[string]any{
		"hookEventName":  "Stop",
		"cwd":            absBase,
		"transcriptPath": transcriptPath,
	})
	if n := HandleHookStdin(bytes.NewReader(agyStopPayload), spoolDir, "node-a"); n != 1 {
		t.Fatalf("P0-2: expected strictly 1 path from final assistant reply (not prompt/tool/thinking), got %d", n)
	}

	// Capture published payloads on mock cleed /agent/v1/docs
	var mu sync.Mutex
	var published []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/docs" || r.Header.Get("Authorization") != "Bearer test-agent-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		published = append(published, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"created":true,"note":{"id":"doc-123456789abc"}}`))
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	cfg := TransportConfig{BaseURL: srv.URL, AgentToken: "test-agent-tok", Host: "node-a"}
	// Flush with 5s debounce -> Stop sets FlushNow=true so it flushes immediately!
	proc, rem := FlushSpool(context.Background(), spoolDir, cfg, 5*time.Second, &logBuf)
	if proc != 1 || rem != 0 {
		t.Fatalf("expected proc=1 rem=0, got proc=%d rem=%d log=%s", proc, rem, logBuf.String())
	}
	mu.Lock()
	if len(published) != 1 || !strings.Contains(published[0]["md"].(string), repPath) {
		t.Fatalf("expected only repPath published, got %d (%s)", len(published), logBuf.String())
	}
	published = nil
	mu.Unlock()

	// P0-3a: Real Hermes `post_llm_call` uses `extra["assistant_response"]` and sets FlushNow=true!
	hermesPostLLM, _ := json.Marshal(map[string]any{
		"hook_event_name": "post_llm_call",
		"cwd":             absBase,
		"profile":         "codex",
		"extra":           map[string]any{"assistant_response": "完整分析见 " + repPath},
	})
	if n := HandleHookStdin(bytes.NewReader(hermesPostLLM), spoolDir, "node-a"); n != 1 {
		t.Fatalf("P0-3a: expected 1 enqueued from Hermes extra.assistant_response, got %d", n)
	}
	proc, rem = FlushSpool(context.Background(), spoolDir, cfg, 5*time.Second, &logBuf)
	if proc != 1 || rem != 0 {
		t.Fatalf("P0-3a: expected immediate flush on post_llm_call, got proc=%d rem=%d", proc, rem)
	}

	// P0-3b: Real Hermes `on_session_end` carries NO paths — MUST promote earlier spooled write to FlushNow=true!
	hermesWrite, _ := json.Marshal(map[string]any{
		"hook_event_name": "post_tool_call",
		"cwd":             absBase,
		"profile":         "codex",
		"tool_name":       "write_file",
		"tool_input":      map[string]any{"path": repPath},
	})
	if n := HandleHookStdin(bytes.NewReader(hermesWrite), spoolDir, "node-a"); n != 1 {
		t.Fatalf("expected 1 enqueued from hermes post_tool_call, got %d", n)
	}
	// Before on_session_end, 5s debounce holds it back
	proc, rem = FlushSpool(context.Background(), spoolDir, cfg, 5*time.Second, &logBuf)
	if proc != 0 || rem != 1 {
		t.Fatalf("expected debounced item held before session end, got proc=%d rem=%d", proc, rem)
	}
	hermesSessionEnd, _ := json.Marshal(map[string]any{
		"hook_event_name": "on_session_end",
		"cwd":             absBase,
		"profile":         "codex",
		"session_id":      "sess-123",
		"extra":           map[string]any{"completed": true},
	})
	_ = HandleHookStdin(bytes.NewReader(hermesSessionEnd), spoolDir, "node-a")
	// Now FlushSpool with 5s debounce MUST flush immediately!
	proc, rem = FlushSpool(context.Background(), spoolDir, cfg, 5*time.Second, &logBuf)
	if proc != 1 || rem != 0 {
		t.Fatalf("P0-3b: expected on_session_end to promote existing spool item for immediate flush, got proc=%d rem=%d", proc, rem)
	}
}

func TestPublishFileRejectsNonJSONAndResolveTransport(t *testing.T) {
	baseDir, err := os.MkdirTemp(".", "autopub-pub-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(baseDir)
	absFile, _ := filepath.Abs(filepath.Join(baseDir, "rep_20261215.md"))
	if err := os.WriteFile(absFile, []byte(sampleReportMD()), 0o644); err != nil {
		t.Fatal(err)
	}

	// P1-3: 200 OK text/html (misconfigured SPA URL) MUST fail loudly!
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<!doctype html><html><body>Clee SPA</body></html>"))
	}))
	defer htmlSrv.Close()

	cfg := TransportConfig{BaseURL: htmlSrv.URL, AgentToken: "t", Host: "node-a"}
	if _, err := PublishFile(context.Background(), cfg, absFile, "", "agent:test@node-a"); err == nil {
		t.Fatalf("P1-3: expected error on 200 text/html SPA catch-all response, got nil")
	}

	// P2-4: Explicit URL MUST clear CLEE_AGENT_SOCKET env var
	t.Setenv("CLEE_AGENT_SOCKET", "/tmp/fake-agent.sock")
	resolved := ResolveAgentTransport("https://clee.example.com/clee", "", "tok", "node-a")
	if resolved.SocketPath != "" || resolved.BaseURL != "https://clee.example.com/clee" {
		t.Fatalf("P2-4: expected explicit URL to clear SocketPath, got %+v", resolved)
	}
}

func TestInjectProvenanceFrontmatterBOMAndEnvComments(t *testing.T) {
	// Nit-2: BOM before frontmatter must NOT cause double frontmatter!
	inBOM := "\uFEFF---\ntitle: \"Custom Title\"\ntags: [a, b]\n---\n\n# Body\nhello"
	out := InjectProvenanceFrontmatter(inBOM, "node-b", "/home/u/report.md")
	if strings.Count(out, "---") != 2 {
		t.Fatalf("Nit-2: expected single frontmatter block after BOM, got:\n%s", out)
	}
	if !strings.Contains(out, `title: "Custom Title"`) || !strings.Contains(out, `source_host: "node-b"`) {
		t.Fatalf("unexpected frontmatter injection:\n%s", out)
	}

	// Nit-2: LoadEnvFile strips inline # comments on unquoted values
	tmpEnv := filepath.Join(t.TempDir(), "agent.env")
	_ = os.WriteFile(tmpEnv, []byte("CLEE_HOST=node-b # tailscale node\nCLEE_URL=\"https://clee.example.com/clee#frag\"\n"), 0o600)
	env := LoadEnvFile(tmpEnv)
	if env["CLEE_HOST"] != "node-b" {
		t.Fatalf("Nit-2: expected inline comment stripped, got %q", env["CLEE_HOST"])
	}
	if env["CLEE_URL"] != "https://clee.example.com/clee#frag" {
		t.Fatalf("expected quoted # preserved, got %q", env["CLEE_URL"])
	}
}
