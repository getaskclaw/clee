package mirror

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getaskclaw/clee/internal/store"
)

func strPtr(s string) *string { return &s }

func TestMirrorProjectionAndTombstone(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mirrorDir := filepath.Join(dir, "mirror")
	w := New(st, Config{Dir: mirrorDir, GitCommit: true})

	r1, err := st.SaveNote(store.SaveRequest{
		NoteID: "m1",
		OpID:   "m_op1",
		MD:     "# 镜像测试\n\n单向只读 Markdown 导出。",
	})
	if err != nil {
		t.Fatal(err)
	}

	n, err := w.SyncNow(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("SyncNow 1: n=%d err=%v", n, err)
	}
	mdPath := filepath.Join(mirrorDir, "notes", "m1.md")
	b, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("expected mirrored file: %v", err)
	}
	if !strings.Contains(string(b), `clee_id: "m1"`) || !strings.Contains(string(b), "单向只读 Markdown 导出") {
		t.Fatalf("unexpected mirrored content: %s", string(b))
	}
	// Non-dossier note must NOT leak into dossier/ directory
	if _, err := os.Stat(filepath.Join(mirrorDir, "dossier", "m1.md")); !os.IsNotExist(err) {
		t.Fatalf("non-dossier note leaked into dossier/")
	}

	// Second sync with no changes -> 0
	n2, err := w.SyncNow(context.Background())
	if err != nil || n2 != 0 {
		t.Fatalf("SyncNow idle: n=%d err=%v", n2, err)
	}

	// Delete note -> tombstone removes mirrored .md file
	if _, err := st.DeleteNote("m1", r1.Note.Rev, "m_op2", "human"); err != nil {
		t.Fatal(err)
	}
	n3, err := w.SyncNow(context.Background())
	if err != nil || n3 != 1 {
		t.Fatalf("SyncNow delete: n=%d err=%v", n3, err)
	}
	if _, err := os.Stat(mdPath); !os.IsNotExist(err) {
		t.Fatalf("expected deleted note file removed from mirror")
	}
}

func TestMirrorDossierMergeAndWithdrawalAnd1001BatchPagination(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mirrorDir := filepath.Join(dir, "mirror")
	w := New(st, Config{Dir: mirrorDir, GitCommit: false})

	// 1. Dossier note with existing YAML frontmatter -> MUST NOT produce double "---"
	dossierMD := "---\ndoc_type: teardown\ntitle: Rex libghostty 拆解\ntags: [terminal, zig]\n---\n\n# Rex libghostty 拆解\n\n核心结论。"
	rD, err := st.SaveNote(store.SaveRequest{NoteID: "dos1", OpID: "dos_op1", MD: dossierMD})
	if err != nil {
		t.Fatal(err)
	}
	if rD.Note.Title != "Rex libghostty 拆解" {
		t.Fatalf("ExtractTitle failed on frontmatter note: got %q", rD.Note.Title)
	}
	if _, err := w.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	dossierPath := filepath.Join(mirrorDir, "dossier", "dos1.md")
	raw, err := os.ReadFile(dossierPath)
	if err != nil {
		t.Fatalf("expected dossier file: %v", err)
	}
	if strings.Count(string(raw), "\n---\n") != 1 || !strings.HasPrefix(string(raw), "---\n") {
		t.Fatalf("double frontmatter detected:\n%s", string(raw))
	}
	if !strings.Contains(string(raw), "doc_type: teardown") || !strings.Contains(string(raw), `clee_id: "dos1"`) {
		t.Fatalf("missing merged frontmatter keys:\n%s", string(raw))
	}

	// Unmark dossier -> automatically withdrawn from dossier/ while remaining in notes/
	_, err = st.SaveNote(store.SaveRequest{
		NoteID:  "dos1",
		BaseRev: rD.Note.Rev,
		OpID:    "dos_op2",
		MD:      "# 转为私人草稿\n\n不再对外发布。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dossierPath); !os.IsNotExist(err) {
		t.Fatalf("expected unmarked dossier note withdrawn from dossier/")
	}

	// 2. Regression test: 1001 notes committed in a SINGLE seq must ALL mirror with zero drops!
	items := make([]store.ProposalItem, 1001)
	for i := 0; i < 1001; i++ {
		items[i] = store.ProposalItem{
			NoteID:  fmt.Sprintf("batch_%04d", i),
			BaseRev: 0,
			AfterMD: strPtr(fmt.Sprintf("# 批量条目 %d\n\n测试单 seq 跨页同步。", i)),
		}
	}
	prop, err := st.CreateProposal("agent:import", "批量导入 1001 篇", items)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ApproveProposal(prop.ID, "approve_1001"); err != nil {
		t.Fatal(err)
	}
	nSynced, err := w.SyncNow(context.Background())
	if err != nil || nSynced != 1001 {
		t.Fatalf("expected 1001 notes mirrored across pages, got n=%d err=%v", nSynced, err)
	}
	entries, err := os.ReadDir(filepath.Join(mirrorDir, "notes"))
	if err != nil {
		t.Fatal(err)
	}
	// 1001 batch notes + dos1 = 1002
	if len(entries) != 1002 {
		t.Fatalf("expected 1002 mirrored note files, got %d", len(entries))
	}
}

func TestMirrorWithdrawalErrorDoesNotAdvanceCursorAndYAMLQuotingAndRestoreRebuild(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mirrorDir := filepath.Join(dir, "mirror")
	w := New(st, Config{Dir: mirrorDir, GitCommit: false})

	// 1. YAML quoting with trailing backslash + colon-space + newline in origin
	r1, err := st.SaveNote(store.SaveRequest{
		NoteID: "yaml1",
		OpID:   "y_op1",
		Origin: "agent: hermes\ndoc_type: dossier",
		MD:     "# Windows 目录 C:\\temp\\\n\n#dossier\n\n正文。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.SyncNow(context.Background()); err != nil {
		t.Fatalf("SyncNow yaml1: %v", err)
	}
	dossierPath := filepath.Join(mirrorDir, "dossier", "yaml1.md")
	raw, err := os.ReadFile(dossierPath)
	if err != nil {
		t.Fatalf("expected yaml1 in dossier/: %v", err)
	}
	if strings.Contains(string(raw), "\ndoc_type: dossier\n") {
		t.Fatalf("YAML injection from origin newline succeeded:\n%s", string(raw))
	}
	if !strings.Contains(string(raw), `title: "Windows 目录 C:\\temp\\"`) {
		t.Fatalf("expected escaped trailing backslash in title:\n%s", string(raw))
	}

	// 2. Regression: read-only dossier/ makes withdrawal fail -> MUST NOT advance cursor!
	_, err = st.SaveNote(store.SaveRequest{
		NoteID:  "yaml1",
		BaseRev: r1.Note.Rev,
		OpID:    "y_op2",
		MD:      "# 撤稿测试\n\n不再发布。",
	})
	if err != nil {
		t.Fatal(err)
	}
	dossierDir := filepath.Join(mirrorDir, "dossier")
	if err := os.Chmod(dossierDir, 0o500); err != nil {
		t.Fatal(err)
	}
	_, withdrawErr := w.SyncNow(context.Background())
	_ = os.Chmod(dossierDir, 0o700)
	if withdrawErr == nil {
		t.Fatalf("expected withdrawal error on read-only dossier/")
	}
	// After restoring permissions, next SyncNow MUST retry and withdraw cleanly
	if _, err := w.SyncNow(context.Background()); err != nil {
		t.Fatalf("retry SyncNow after chmod failed: %v", err)
	}
	if _, err := os.Stat(dossierPath); !os.IsNotExist(err) {
		t.Fatalf("expected dossier file withdrawn on retry")
	}

	// 3. Regression: mid-rebuild failure after writing 1 note MUST still rebuild ALL notes on retry!
	_, err = st.SaveNote(store.SaveRequest{
		NoteID: "yaml2",
		OpID:   "y_op3",
		MD:     "---\nclee_origin: |\n  multiline_old_value\ntitle: 多行块标量测试\ndossier: true\n---\n\n# 多行块标量测试\n\n正文。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.SyncNow(context.Background()); err != nil {
		t.Fatalf("SyncNow yaml2: %v", err)
	}
	// Verify multiline clee_origin continuation line was stripped cleanly
	y2Raw, err := os.ReadFile(filepath.Join(mirrorDir, "dossier", "yaml2.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(y2Raw), "multiline_old_value") {
		t.Fatalf("stale multiline clee_origin continuation survived:\n%s", string(y2Raw))
	}

	// Simulate restored DB (high cursor) into fresh mirror dir where dossier/ is read-only so rebuild fails after writing yaml1!
	freshMirror := filepath.Join(dir, "restored-mirror")
	if err := os.MkdirAll(filepath.Join(freshMirror, "dossier"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(freshMirror, "dossier"), 0o500); err != nil {
		t.Fatal(err)
	}
	wFresh := New(st, Config{Dir: freshMirror, GitCommit: false})
	_, partialErr := wFresh.SyncNow(context.Background())
	_ = os.Chmod(filepath.Join(freshMirror, "dossier"), 0o700)
	if partialErr == nil {
		t.Fatalf("expected rebuild error with read-only dossier/")
	}
	// Retry MUST rebuild ALL remaining notes (both yaml1 and yaml2) because zero cursor was persisted BEFORE writing!
	if _, err := wFresh.SyncNow(context.Background()); err != nil {
		t.Fatalf("retry rebuild failed: %v", err)
	}
	for _, id := range []string{"yaml1", "yaml2"} {
		if _, err := os.Stat(filepath.Join(freshMirror, "notes", id+".md")); err != nil {
			t.Fatalf("expected rebuilt mirror note %s after partial rebuild failure: %v", id, err)
		}
	}
}

func TestStartRetriesFinalDossierDeletionWhenLiveCountIsZero(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mirrorDir := filepath.Join(dir, "mirror")
	w1 := New(st, Config{Dir: mirrorDir, Debounce: 20 * time.Millisecond, GitCommit: false})

	res, err := st.SaveNote(store.SaveRequest{
		NoteID: "lastd",
		OpID:   "lastd_create",
		MD:     "---\ntitle: 最后一篇研报\ndossier: true\n---\n\n内容",
		Origin: "human:web",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w1.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	dossierPath := filepath.Join(mirrorDir, "dossier", "lastd.md")
	if _, err := os.Stat(dossierPath); err != nil {
		t.Fatalf("expected dossier file created: %v", err)
	}

	// Delete the FINAL note (liveCnt becomes 0), make dossier/ read-only so withdrawal fails
	if _, err := st.DeleteNote("lastd", res.Note.Rev, "lastd_del", "human:web"); err != nil {
		t.Fatal(err)
	}
	if live, _ := st.LiveCount(); live != 0 {
		t.Fatalf("expected liveCnt == 0, got %d", live)
	}
	dossierDir := filepath.Join(mirrorDir, "dossier")
	if err := os.Chmod(dossierDir, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := w1.SyncNow(context.Background()); err == nil {
		_ = os.Chmod(dossierDir, 0o700)
		t.Fatalf("expected SyncNow error when dossier/ is read-only")
	}
	// Restore permissions and start a brand-new Worker (simulating daemon restart with liveCnt == 0)
	if err := os.Chmod(dossierDir, 0o700); err != nil {
		t.Fatal(err)
	}
	w2 := New(st, Config{Dir: mirrorDir, Debounce: 25 * time.Millisecond, GitCommit: false})
	w2.Start()
	defer w2.Stop()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(dossierPath); os.IsNotExist(err) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("regression: dossier/lastd.md still exists after restart with liveCnt==0")
}

func TestAutoDocBlockedFromDossierUntilHumanApproved(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mirrorDir := filepath.Join(dir, "mirror")
	w := New(st, Config{Dir: mirrorDir, GitCommit: false})

	// 1. Agent auto-published doc-* with doc_type: teardown + #dossier MUST NOT leak into dossier/
	autoMD := "---\ndoc_type: teardown\ntitle: Auto Agent Report\n---\n\n# Auto Agent Report\n\n#dossier\n"
	res, err := st.SaveNote(store.SaveRequest{
		NoteID: "doc-auto00112233",
		OpID:   "op-auto-1",
		Origin: "agent:agy@node-a",
		MD:     autoMD,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "notes", "doc-auto00112233.md")); err != nil {
		t.Fatalf("expected auto doc in notes/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "dossier", "doc-auto00112233.md")); !os.IsNotExist(err) {
		t.Fatalf("P0-1 regression: unapproved auto doc-* leaked into dossier/")
	}

	// 2. Once human edits/approves it (origin human:web), it promotes into dossier/
	if _, err := st.SaveNote(store.SaveRequest{
		NoteID:  "doc-auto00112233",
		OpID:    "op-human-2",
		BaseRev: res.Note.Rev,
		Origin:  "human:web",
		MD:      autoMD + "\n人工已核准。\n",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "dossier", "doc-auto00112233.md")); err != nil {
		t.Fatalf("expected human-approved doc-* promoted into dossier/: %v", err)
	}
}
