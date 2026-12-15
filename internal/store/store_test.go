package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func strPtr(s string) *string { return &s }

func TestCJKSearchAndDerivedIndexes(t *testing.T) {
	st := openTestStore(t)

	ver, err := st.SQLiteVersion()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SQLite version: %s", ver)

	res, err := st.SaveNote(SaveRequest{
		NoteID: "note_arch",
		OpID:   "op1",
		MD: "# 个人知识库架构评审\n\n" +
			"使用 **SQLite**架构 与 contentless CJK-spaced FTS5，关联 [[knowledge-hub]]。\n" +
			"- [ ] 完成 Go 单二进制 MVP\n" +
			"直接采用 Go 后端 + 轻量 PWA 先行 #decision\n",
	})
	if err != nil {
		t.Fatalf("SaveNote: %v", err)
	}
	if res.Note.Title != "个人知识库架构评审" || res.Note.Rev != 1 {
		t.Fatalf("unexpected note: %+v", res.Note)
	}

	// Verify 1-char, 2-char, 3-char, mixed, and multi-term Chinese search
	for _, q := range []string{"知", "知识", "知识库", "架构评审", "SQLite架构", "知识库 评审", "knowledge-hub"} {
		hits, err := st.Search(q, 10)
		if err != nil {
			t.Fatalf("Search(%q) err: %v", q, err)
		}
		if len(hits) != 1 || hits[0].ID != "note_arch" {
			t.Fatalf("Search(%q) got %+v, want 1 hit note_arch", q, hits)
		}
	}

	// Verify #todo and #decision extraction + toggle
	todos, err := st.ListItems("todo", 10)
	if err != nil || len(todos) != 1 || todos[0].Text != "完成 Go 单二进制 MVP" {
		t.Fatalf("unexpected todos: %+v err=%v", todos, err)
	}
	decisions, err := st.ListItems("decision", 10)
	if err != nil || len(decisions) != 1 || !strings.Contains(decisions[0].Text, "Go 后端") {
		t.Fatalf("unexpected decisions: %+v err=%v", decisions, err)
	}

	toggled, err := st.ToggleTodo("note_arch", todos[0].LineNo, "op_toggle_1")
	if err != nil {
		t.Fatalf("ToggleTodo: %v", err)
	}
	if !strings.Contains(toggled.MD, "- [x] 完成 Go 单二进制 MVP") {
		t.Fatalf("expected checked box, got %q", toggled.MD)
	}
	todosAfter, _ := st.ListItems("todo", 10)
	if len(todosAfter) != 0 {
		t.Fatalf("expected 0 open todos after toggle, got %+v", todosAfter)
	}

	// Verify FTS5 update & delete cleanliness (contentless_delete=1)
	_, err = st.SaveNote(SaveRequest{
		NoteID:  "note_arch",
		BaseRev: toggled.Rev,
		OpID:    "op_upd",
		MD:      "# 改名后的新文档\n\n全新内容测试。",
	})
	if err != nil {
		t.Fatalf("update SaveNote: %v", err)
	}
	oldHits, _ := st.Search("知识库", 10)
	if len(oldHits) != 0 {
		t.Fatalf("stale FTS token survived update: %+v", oldHits)
	}
	newHits, _ := st.Search("改名", 10)
	if len(newHits) != 1 {
		t.Fatalf("new FTS token missing: %+v", newHits)
	}

	// Verify RebuildDerivedIndexes produces identical searchable state
	if err := st.RebuildDerivedIndexes(); err != nil {
		t.Fatalf("RebuildDerivedIndexes: %v", err)
	}
	rebuiltHits, _ := st.Search("新文档", 10)
	if len(rebuiltHits) != 1 {
		t.Fatalf("rebuilt FTS missing hit: %+v", rebuiltHits)
	}
}

func TestOpIDIdempotencyAndConflictToProposal(t *testing.T) {
	st := openTestStore(t)

	// Same op_id + same payload -> idempotent replay, zero duplicate notes
	r1, err := st.SaveNote(SaveRequest{NoteID: "n1", OpID: "op_same", MD: "地铁闪念"})
	if err != nil || r1.Idempotent {
		t.Fatalf("first capture failed: %+v err=%v", r1, err)
	}
	r2, err := st.SaveNote(SaveRequest{NoteID: "n1", OpID: "op_same", MD: "地铁闪念"})
	if err != nil || !r2.Idempotent || r2.Seq != r1.Seq {
		t.Fatalf("idempotent replay failed: %+v err=%v", r2, err)
	}

	// Same op_id + DIFFERENT payload -> ErrOpIDConflict
	if _, err := st.SaveNote(SaveRequest{NoteID: "n1", OpID: "op_same", MD: "篡改内容"}); !errors.Is(err, ErrOpIDConflict) {
		t.Fatalf("expected ErrOpIDConflict, got %v", err)
	}

	// Append never 412s even without knowing current rev
	r3, err := st.SaveNote(SaveRequest{NoteID: "n1", OpID: "op_append", Append: true, MD: "补充一条想法"})
	if err != nil || r3.Note.Rev != 2 || !strings.Contains(r3.Note.MD, "地铁闪念") || !strings.Contains(r3.Note.MD, "补充一条想法") {
		t.Fatalf("append failed: %+v err=%v", r3, err)
	}

	// Stale full-note save with ConflictToProposal=true routes safely into Proposals Inbox
	rConf, err := st.SaveNote(SaveRequest{
		NoteID:             "n1",
		OpID:               "op_stale",
		BaseRev:            1, // stale, current is 2
		MD:                 "飞机上离线改的版本",
		Origin:             "mobile",
		ConflictToProposal: true,
	})
	if err != nil || !rConf.Conflict || rConf.ProposalID == "" || rConf.CurrentRev != 2 {
		t.Fatalf("conflict-to-proposal failed: %+v err=%v", rConf, err)
	}
	props, err := st.ListProposals("pending", 10)
	if err != nil || len(props) != 1 || props[0].ID != rConf.ProposalID {
		t.Fatalf("expected 1 conflict proposal, got %+v err=%v", props, err)
	}
}

func TestProposalApprovalAndSafeUndo(t *testing.T) {
	st := openTestStore(t)

	_, err := st.SaveNote(SaveRequest{NoteID: "a", OpID: "op_a1", MD: "原文 A"})
	if err != nil {
		t.Fatal(err)
	}

	// Agent creates a batch proposal: modify 'a' + create 'b'
	prop, err := st.CreateProposal("agent:hermes", "整理笔记并抽出摘要", []ProposalItem{
		{NoteID: "a", BaseRev: 1, AfterMD: strPtr("整理后的 A")},
		{NoteID: "b", BaseRev: 0, AfterMD: strPtr("# 新建摘要 B\n\n关联 [[a]]")},
	})
	if err != nil {
		t.Fatalf("CreateProposal: %v", err)
	}

	// Approve batch atomically
	seq, idem, err := st.ApproveProposal(prop.ID, "op_approve_1")
	if err != nil || idem || seq <= 0 {
		t.Fatalf("ApproveProposal failed: seq=%d idem=%v err=%v", seq, idem, err)
	}

	// Approving again with a new op_id must fail closed
	if _, _, err := st.ApproveProposal(prop.ID, "op_approve_2"); !errors.Is(err, ErrProposalClosed) {
		t.Fatalf("expected ErrProposalClosed, got %v", err)
	}

	// Verify backlink from b -> a
	bl, err := st.GetBacklinks("a", "整理后的 A")
	if err != nil || len(bl) != 1 || bl[0].FromID != "b" {
		t.Fatalf("expected backlink from b, got %+v err=%v", bl, err)
	}

	// Case 1: Clean batch Undo (neither a nor b edited since approval) -> immediate reverse commit
	u1, err := st.UndoCommit(seq, "op_undo_1")
	if err != nil || !u1.Undone {
		t.Fatalf("clean UndoCommit failed: %+v err=%v", u1, err)
	}
	noteA, err := st.GetNote("a")
	if err != nil || noteA.MD != "原文 A" {
		t.Fatalf("note a not restored: %+v err=%v", noteA, err)
	}
	if _, err := st.GetNote("b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("note b should be tombstoned after undo, got err=%v", err)
	}

	// Case 2: Approve another batch, then human edits 'a', then click Undo -> MUST NOT overwrite human edit; creates reverse Proposal!
	prop2, err := st.CreateProposal("agent:hermes", "第二批整理", []ProposalItem{
		{NoteID: "a", BaseRev: noteA.Rev, AfterMD: strPtr("Agent 第二版 A")},
	})
	if err != nil {
		t.Fatal(err)
	}
	seq2, _, err := st.ApproveProposal(prop2.ID, "op_approve_p2")
	if err != nil {
		t.Fatal(err)
	}
	// Human edits 'a' after accepting
	_, err = st.SaveNote(SaveRequest{
		NoteID:  "a",
		OpID:    "op_human_after",
		BaseRev: noteA.Rev + 1,
		MD:      "作者自己新补充的重要内容",
	})
	if err != nil {
		t.Fatal(err)
	}

	u2, err := st.UndoCommit(seq2, "op_undo_2")
	if err != nil {
		t.Fatalf("UndoCommit after human edit failed: %v", err)
	}
	if u2.Undone || u2.ProposalID == "" || len(u2.DriftedNotes) != 1 || u2.DriftedNotes[0] != "a" {
		t.Fatalf("expected safe reverse proposal on drifted undo, got %+v", u2)
	}
	// Human edit MUST still be intact!
	stillHuman, _ := st.GetNote("a")
	if stillHuman.MD != "作者自己新补充的重要内容" {
		t.Fatalf("human edit was overwritten! got %q", stillHuman.MD)
	}
}

func TestChangesBackupAndRejectLock(t *testing.T) {
	st := openTestStore(t)

	r1, err := st.SaveNote(SaveRequest{NoteID: "c1", OpID: "c_op1", MD: "第一条"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DeleteNote("c1", r1.Note.Rev, "c_op2", "human")
	if err != nil {
		t.Fatal(err)
	}

	ch, err := st.Changes(0, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.Changes) != 1 || !ch.Changes[0].Deleted || ch.LatestSeq < 2 {
		t.Fatalf("unexpected changes: %+v", ch)
	}

	// Composite cursor (seq, note_id) pagination across 1001 notes in a SINGLE seq
	batch := make([]ProposalItem, 1001)
	for i := 0; i < 1001; i++ {
		batch[i] = ProposalItem{NoteID: NewULID(), BaseRev: 0, AfterMD: strPtr("批量条目")}
	}
	bp, err := st.CreateProposal("agent:batch", "1001 篇分页测试", batch)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ApproveProposal(bp.ID, "op_b1001"); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	cSeq, cID := ch.NextSeq, ch.NextAfterID
	pages := 0
	for {
		page, err := st.Changes(cSeq, cID, 400)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, r := range page.Changes {
			seen[r.ID] = true
		}
		cSeq, cID = page.NextSeq, page.NextAfterID
		if !page.HasMore {
			break
		}
	}
	if len(seen) != 1001 || pages != 3 {
		t.Fatalf("composite cursor pagination failed: seen=%d pages=%d", len(seen), pages)
	}

	// Reject locks proposal against approval
	p, err := st.CreateProposal("agent:hermes", "噪音整理", []ProposalItem{{NoteID: "x1", BaseRev: 0, AfterMD: strPtr("x")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RejectProposal(p.ID); err != nil {
		t.Fatalf("RejectProposal: %v", err)
	}
	if _, _, err := st.ApproveProposal(p.ID, "op_try_rejected"); !errors.Is(err, ErrProposalClosed) {
		t.Fatalf("expected ErrProposalClosed, got %v", err)
	}

	// Online VACUUM INTO backup + BackupBundle (clee.db + assets/) restore test
	asset, err := st.SaveAsset("image/png", "png", []byte("\x89PNG\r\n\x1a\nFAKEPNG"))
	if err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(t.TempDir(), "bundle-restore")
	copiedAssets, err := st.BackupBundle(bundleDir)
	if err != nil || copiedAssets != 1 {
		t.Fatalf("BackupBundle failed: copied=%d err=%v", copiedAssets, err)
	}
	bakStore, err := Open(filepath.Join(bundleDir, "clee.db"), filepath.Join(bundleDir, "assets"))
	if err != nil {
		t.Fatalf("open restored bundle: %v", err)
	}
	defer bakStore.Close()
	chk, err := bakStore.IntegrityCheck()
	if err != nil || chk != "ok" {
		t.Fatalf("backup integrity check failed: %q err=%v", chk, err)
	}
	if _, diskPath, err := bakStore.GetAssetPath(asset.ID); err != nil {
		t.Fatalf("restored bundle missing asset: %v", err)
	} else if restoredBytes, err := os.ReadFile(diskPath); err != nil || string(restoredBytes) != "\x89PNG\r\n\x1a\nFAKEPNG" {
		t.Fatalf("restored asset bytes mismatch: path=%q err=%v", diskPath, err)
	}

	// Regression: truncated or missing source asset MUST fail BackupBundle AND preserve existing valid backup!
	_, origAssetPath, err := st.GetAssetPath(asset.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(origAssetPath, []byte("CORRUPT"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BackupBundle(bundleDir); err == nil {
		t.Fatalf("expected BackupBundle to fail on corrupted/truncated asset")
	}
	// Previous valid backup MUST remain intact!
	if b, err := os.ReadFile(filepath.Join(bundleDir, "assets", asset.ID+".png")); err != nil || string(b) != "\x89PNG\r\n\x1a\nFAKEPNG" {
		t.Fatalf("previous valid backup was corrupted on failed BackupBundle: err=%v data=%q", err, string(b))
	}
	if err := os.Remove(origAssetPath); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BackupBundle(bundleDir); err == nil {
		t.Fatalf("expected BackupBundle to fail on missing source asset")
	}
}

func TestFrontmatterNestedKeysCommentsTildeFencesAndPinSync(t *testing.T) {
	st := openTestStore(t)

	// Nested source.title & nested dossier: true must NOT hijack top-level title or dossier: false
	md1 := "---\ndossier: false\nsource:\n  title: 嵌套标题不应抢占\n  dossier: true\n---\n\n# 真实正文标题\n\n~~~\n#dossier\n~~~\n"
	r1, err := st.SaveNote(SaveRequest{NoteID: "fm1", OpID: "fm_op1", MD: md1})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Note.Title != "真实正文标题" {
		t.Fatalf("nested title hijacked ExtractTitle: got %q", r1.Note.Title)
	}
	if IsDossier(md1) {
		t.Fatalf("expected IsDossier=false for top-level dossier: false + tilde fence")
	}

	// Inline YAML comments must be stripped cleanly
	md2 := "---\ntitle: 带注释标题 # 行尾注释\ndossier: true # 确认发布\n---\n\n正文。"
	if ExtractTitle(md2) != "带注释标题" {
		t.Fatalf("inline comment leaked into title: %q", ExtractTitle(md2))
	}
	if !IsDossier(md2) {
		t.Fatalf("dossier: true # comment failed to promote")
	}

	// TogglePin reflected in ChangesResponse.PinnedIDs
	if err := st.TogglePin("fm1", true); err != nil {
		t.Fatal(err)
	}
	ch, err := st.Changes(r1.Seq, "fm1", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.PinnedIDs) != 1 || ch.PinnedIDs[0] != "fm1" {
		t.Fatalf("expected fm1 in PinnedIDs, got %+v", ch.PinnedIDs)
	}

	// Regression: unclosed leading "---" horizontal rule MUST NOT swallow todos/decisions/links
	hrMD := "---\n\n# 水平分隔线开头的笔记\n\n- [ ] 待办不应被吞\n重要决策 #decision\n关联 [[fm1]]\n"
	items, links := ExtractDerived(hrMD)
	if len(items) != 2 || len(links) != 1 || links[0] != "fm1" {
		t.Fatalf("unclosed leading --- swallowed derived items/links: items=%+v links=%+v", items, links)
	}

	// Regression: empty YAML frontmatter (---\n--- AND ---\n\n---) MUST keep exact 1-based line_no
	// aligned with ToggleCheckboxLine / ToggleTodo!
	cases := []struct {
		name      string
		md        string
		wantLines []int
	}{
		{"zero_lines_fm", "---\n---\n- [ ] first\n- [ ] second\n", []int{3, 4}},
		{"one_blank_line_fm", "---\n\n---\n- [ ] first\n- [ ] second\n", []int{4, 5}},
		{"two_blank_lines_fm", "---\n\n\n---\n- [ ] first\n- [ ] second\n", []int{5, 6}},
	}
	for _, tc := range cases {
		gotItems, _ := ExtractDerived(tc.md)
		if len(gotItems) != 2 || gotItems[0].LineNo != tc.wantLines[0] || gotItems[1].LineNo != tc.wantLines[1] {
			t.Fatalf("%s: expected line_no %v, got %+v", tc.name, tc.wantLines, gotItems)
		}
		toggled, ok := ToggleCheckboxLine(tc.md, gotItems[0].LineNo)
		if !ok || !strings.Contains(toggled, "- [x] first") || !strings.Contains(toggled, "- [ ] second") {
			t.Fatalf("%s: toggling first todo at line %d failed: ok=%v md=%q", tc.name, gotItems[0].LineNo, ok, toggled)
		}
	}
}

func TestListNotesFilteredAndItemsExcludeAutoDocs(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Create 1 personal note and 2 auto doc-* reports containing - [ ] todos and #decision
	if _, err := st.SaveNote(SaveRequest{
		NoteID: "note-human-1",
		OpID:   "op-h1",
		Origin: "human:web",
		MD:     "# 个人随记\n- [ ] 人类待办\n决定使用方案 A #decision\n",
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"doc-aaaa11112222", "doc-bbbb33334444"} {
		if _, err := st.SaveNote(SaveRequest{
			NoteID: id,
			OpID:   "op-" + id,
			Origin: "agent:agy@node-a",
			MD:     "# 自动报告 " + id + "\n- [ ] 报告内检查项不应污染今日聚焦\n报告决策 #decision\n",
		}); err != nil {
			t.Fatal(err)
		}
	}

	humanList, err := st.ListNotesFiltered("human", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(humanList) != 1 || humanList[0].ID != "note-human-1" {
		t.Fatalf("P1-6: expected 1 human note, got %+v", humanList)
	}

	docList, err := st.ListNotesFiltered("doc", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(docList) != 2 {
		t.Fatalf("P1-6: expected 2 doc-* notes, got %+v", docList)
	}

	items, err := st.ListItems("", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("P1-6: expected only 2 human Today Focus items (no doc-* pollution), got %+v", items)
	}
	for _, it := range items {
		if strings.HasPrefix(it.NoteID, "doc-") {
			t.Fatalf("P1-6: doc-* item leaked into Today Focus: %+v", it)
		}
	}
}
