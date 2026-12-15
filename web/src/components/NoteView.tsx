import { For, Show, createEffect, createMemo, createSignal, onCleanup, onMount } from "solid-js";
import { withBase } from "../base";
import {
  type NoteDetail,
  captureNote,
  clearLocalPendingOpOnly,
  completeLocalPending,
  deleteNote,
  discardLocalPending,
  fetchNote,
  flushOfflineQueue,
  saveNote,
  togglePin,
  uploadImageAsset,
} from "../api";
import { extractNoteMeta, formatRelativeTime, renderMarkdownWithToc } from "../markdown";

interface Props {
  noteID: string;
  exporterAvailable: boolean;
  onBack: () => void;
  onOpenNote: (id: string) => void;
  onOpenProposals: () => void;
  onSearchWiki: (target: string) => void;
  onRefreshGlobal: () => Promise<void>;
  onToast: (msg: string) => void;
}

interface StoredDraft {
  baseRev: number;
  md: string;
}

function draftStorageKey(id: string): string {
  return `clee_note_draft_v2:${id}`;
}

function legacyDraftStorageKey(id: string): string {
  return `clee_draft:${id}`;
}

function readStoredDraft(id: string): StoredDraft | null {
  try {
    const raw = window.sessionStorage.getItem(draftStorageKey(id));
    if (raw !== null) {
      try {
        const parsed = JSON.parse(raw) as Record<string, unknown>;
        if (
          parsed &&
          typeof parsed === "object" &&
          !Array.isArray(parsed) &&
          Object.keys(parsed).length === 3 &&
          parsed.__clee_draft === 2 &&
          typeof parsed.md === "string" &&
          typeof parsed.baseRev === "number" &&
          Number.isInteger(parsed.baseRev) &&
          parsed.baseRev >= 0
        ) {
          return { baseRev: parsed.baseRev, md: parsed.md };
        }
      } catch {
        // corrupt v2 payload -> fall back safely
      }
      return { baseRev: 0, md: raw };
    }
    if (id !== "__capture__") {
      const legacy = window.sessionStorage.getItem(legacyDraftStorageKey(id));
      if (legacy !== null) {
        // Always treat legacy plain-text drafts as raw text with baseRev=0 so saving
        // against any rev>0 server note goes through conflict protection instead of overwriting.
        return { baseRev: 0, md: legacy };
      }
    }
    return null;
  } catch {
    return null;
  }
}

function writeStoredDraft(id: string, value: StoredDraft | null): void {
  try {
    if (id !== "__capture__") {
      window.sessionStorage.removeItem(legacyDraftStorageKey(id));
    }
    if (value === null) {
      window.sessionStorage.removeItem(draftStorageKey(id));
    } else {
      window.sessionStorage.setItem(
        draftStorageKey(id),
        JSON.stringify({ __clee_draft: 2, baseRev: value.baseRev, md: value.md })
      );
    }
  } catch {
    // ignore private-mode or quota errors
  }
}

export function NoteView(props: Props) {
  const [detail, setDetail] = createSignal<NoteDetail | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [editing, setEditing] = createSignal(false);
  const [draft, setDraft] = createSignal("");
  const [draftBaseRev, setDraftBaseRev] = createSignal<number | null>(null);
  const [saving, setSaving] = createSignal(false);
  const [error, setError] = createSignal("");
  const [conflictNotice, setConflictNotice] = createSignal<{
    proposalID?: string;
    currentRev?: number;
    currentMD?: string;
  } | null>(null);
  let viewSeq = 0;

  function isCurrentView(seq: number, id: string): boolean {
    return seq === viewSeq && props.noteID === id;
  }

  function updateDraft(nextVal: string) {
    setDraft(nextVal);
    const cur = detail();
    if (!cur) return;
    if (nextVal !== cur.note.md) {
      const baseRev = draftBaseRev() ?? cur.note.rev;
      setDraftBaseRev(baseRev);
      writeStoredDraft(cur.note.id, { baseRev, md: nextVal });
    } else {
      setDraftBaseRev(null);
      writeStoredDraft(cur.note.id, null);
    }
  }

  async function load(id: string, seq: number = viewSeq) {
    if (!isCurrentView(seq, id)) return;
    setLoading(true);
    setError("");
    try {
      const d = await fetchNote(id);
      if (!isCurrentView(seq, id)) return;
      setDetail(d);
      const savedDraft = readStoredDraft(id);
      if (savedDraft !== null && savedDraft.md !== d.note.md) {
        setDraft(savedDraft.md);
        setDraftBaseRev(savedDraft.baseRev);
      } else {
        if (savedDraft !== null) writeStoredDraft(id, null);
        setDraft(d.note.md);
        setDraftBaseRev(null);
      }
    } catch (err) {
      if (!isCurrentView(seq, id)) return;
      setError((err as Error).message);
    } finally {
      if (isCurrentView(seq, id)) setLoading(false);
    }
  }

  createEffect(() => {
    const id = props.noteID;
    const seq = ++viewSeq;
    setDetail(null);
    setDraft("");
    setEditing(false);
    setSaving(false);
    setConflictNotice(null);
    setDraftBaseRev(null);
    void load(id, seq);
  });

  onCleanup(() => {
    viewSeq += 1;
  });

  onMount(() => {
    const onKey = (e: KeyboardEvent) => {
      if (editing()) {
        if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
          e.preventDefault();
          void handleSave();
        }
        return;
      }
      const tag = (e.target as HTMLElement | null)?.tagName;
      if (tag === "INPUT" || tag === "TEXTAREA") return;
      if (e.key === "e" && !e.metaKey && !e.ctrlKey && !e.altKey) {
        e.preventDefault();
        setEditing(true);
      }
    };
    window.addEventListener("keydown", onKey);
    onCleanup(() => window.removeEventListener("keydown", onKey));
  });

  async function handleSave() {
    const d = detail();
    if (!d || saving() || d.note.id !== props.noteID) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    const submitBaseRev = draftBaseRev() ?? d.note.rev;
    const submittedMD = draft();
    setSaving(true);
    try {
      const res = await saveNote(noteId, submitBaseRev, submittedMD);
      if (res.conflict) {
        if (!isCurrentView(seq, noteId)) {
          void props.onRefreshGlobal();
          return;
        }
        // If user kept typing while a conflicting slow PUT was in flight,
        // NEVER navigate away and wipe their newer input! Stay in edit mode with live draft intact.
        if (draft() !== submittedMD) {
          setConflictNotice({
            proposalID: res.proposal_id,
            currentRev: res.current_rev,
            currentMD: res.current_md,
          });
          props.onToast("检测到并发修改：旧快照已转入提案箱，编辑区已保留你的最新输入");
          void props.onRefreshGlobal();
          return;
        }
        writeStoredDraft(noteId, null);
        setDraftBaseRev(null);
        props.onToast("检测到并发修改，你的编辑已自动转入「提案审批箱」，未丢任何内容");
        await props.onRefreshGlobal();
        if (isCurrentView(seq, noteId)) props.onOpenProposals();
        return;
      }
      // ONLY clear pendingOp when saving a local-only rev===0 draft
      // OR when submittedMD matches the pending draft verbatim. Editing the server note (rev > 0)
      // MUST NEVER silently delete an unresolved conflicting offline draft!
      const shouldCompletePending = Boolean(
        res.note && d.pendingOp && (d.note.rev === 0 || submittedMD === d.pendingOp.md)
      );
      if (shouldCompletePending && res.note && d.pendingOp) {
        await completeLocalPending(d.pendingOp.op_id, res.note).catch(() => {});
      }
      if (!isCurrentView(seq, noteId)) {
        // User navigated to another note while this PUT was in flight: clear the completed draft
        // for noteId only (if still matching) and NEVER overwrite the newly opened note's detail/draft!
        const stored = readStoredDraft(noteId);
        if (stored && stored.md === submittedMD) {
          writeStoredDraft(noteId, null);
        } else if (stored && res.note) {
          writeStoredDraft(noteId, { baseRev: res.note.rev, md: stored.md });
        }
        void props.onRefreshGlobal();
        return;
      }
      setConflictNotice(null);
      // If user kept typing while PUT was in flight, stay in edit mode,
      // preserve the live draft untouched, and advance detail.note.rev for the next save!
      if (draft() !== submittedMD) {
        if (res.note) {
          setDetail((prev) =>
            prev && prev.note.id === noteId
              ? {
                  ...prev,
                  note: res.note!,
                  offline: false,
                  pendingOp: shouldCompletePending ? undefined : prev.pendingOp,
                }
              : prev
          );
          setDraftBaseRev(res.note.rev);
          writeStoredDraft(noteId, { baseRev: res.note.rev, md: draft() });
        }
        props.onToast("已保存上一版，编辑区保留了你的最新输入（按 ⌘S 再次保存）");
        void props.onRefreshGlobal();
        return;
      }
      setEditing(false);
      setDraftBaseRev(null);
      writeStoredDraft(noteId, null);
      props.onToast("已保存新版本");
      await load(noteId, seq);
      await props.onRefreshGlobal();
    } catch (err) {
      if (isCurrentView(seq, noteId)) {
        props.onToast(`保存失败：${(err as Error).message}`);
      }
    } finally {
      if (isCurrentView(seq, noteId)) setSaving(false);
    }
  }

  async function handlePin() {
    const d = detail();
    if (!d) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    try {
      const next = !d.note.pinned;
      await togglePin(noteId, next);
      if (!isCurrentView(seq, noteId)) {
        void props.onRefreshGlobal();
        return;
      }
      props.onToast(next ? "已置顶" : "已取消置顶");
      await load(noteId, seq);
      await props.onRefreshGlobal();
    } catch (err) {
      if (isCurrentView(seq, noteId)) props.onToast(`置顶失败：${(err as Error).message}`);
    }
  }

  async function handleDelete() {
    const d = detail();
    if (!d) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    if (!window.confirm(`确定删除「${d.note.title}」吗？（删除为可撤销墓碑记录）`)) return;
    try {
      await deleteNote(noteId, d.note.rev);
      writeStoredDraft(noteId, null);
      await props.onRefreshGlobal();
      if (!isCurrentView(seq, noteId)) return;
      props.onToast("已删除笔记");
      props.onBack();
    } catch (err) {
      if (isCurrentView(seq, noteId)) props.onToast(`删除失败：${(err as Error).message}`);
    }
  }

  async function handleRetryPending() {
    const d = detail();
    if (!d?.pendingOp) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    const res = await flushOfflineQueue();
    await props.onRefreshGlobal();
    if (!isCurrentView(seq, noteId)) return;
    if (res.remaining === 0) {
      props.onToast("离线笔记已同步成功");
      await load(noteId, seq);
    } else {
      props.onToast("同步仍未成功，请查看失败原因或稍后重试");
      await load(noteId, seq);
    }
  }

  async function handleDiscardPending() {
    const d = detail();
    if (!d?.pendingOp || saving()) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    if (!window.confirm("确定丢弃这条未同步的本地草稿吗？丢弃前可先复制正文或另存为新笔记。")) return;
    const preserveServer = d.note.rev > 0;
    await discardLocalPending(d.pendingOp.op_id, d.pendingOp.note_id, preserveServer);
    if (!isCurrentView(seq, noteId)) {
      void props.onRefreshGlobal();
      return;
    }
    props.onToast("已清理该待同步草稿");
    if (preserveServer) {
      // Clear pendingOp banner in place WITHOUT calling load(), so any unsaved edits
      // currently open in the editor textarea are NEVER overwritten!
      setDetail((prev) => (prev && prev.note.id === noteId ? { ...prev, pendingOp: undefined } : prev));
      void props.onRefreshGlobal();
    } else {
      await props.onRefreshGlobal();
      if (isCurrentView(seq, noteId)) props.onBack();
    }
  }

  async function handleSavePendingAsNew() {
    const d = detail();
    if (!d?.pendingOp || saving()) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    setSaving(true);
    try {
      const created = await captureNote(d.pendingOp.md);
      await clearLocalPendingOpOnly(d.pendingOp.op_id);
      if (!isCurrentView(seq, noteId)) {
        void props.onRefreshGlobal();
        return;
      }
      setDetail((prev) => (prev && prev.note.id === noteId ? { ...prev, pendingOp: undefined } : prev));
      await props.onRefreshGlobal();
      if (!isCurrentView(seq, noteId)) return;
      // If user is actively editing unsaved server changes, NEVER navigate away
      // and wipe their editor draft! Keep them in edit mode with live draft intact.
      if (editing() && draft() !== d.note.md) {
        props.onToast(
          created.offline
            ? "离线草稿已另存为新本地笔记，当前编辑区内容已保留"
            : "本地冲突草稿已另存为新笔记，当前编辑区内容已保留"
        );
        return;
      }
      props.onToast(created.offline ? "已另存为新离线草稿" : "本地冲突草稿已另存为新笔记");
      props.onOpenNote(created.note_id);
    } catch (err) {
      if (isCurrentView(seq, noteId)) props.onToast(`另存失败：${(err as Error).message}`);
    } finally {
      if (isCurrentView(seq, noteId)) setSaving(false);
    }
  }

  async function handleCopyPending() {
    const d = detail();
    if (!d?.pendingOp || d.note.id !== props.noteID) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    try {
      await navigator.clipboard.writeText(d.pendingOp.md);
      if (isCurrentView(seq, noteId)) props.onToast("已复制本地草稿到剪贴板");
    } catch {
      if (isCurrentView(seq, noteId)) props.onToast("浏览器限制了剪贴板，请直接从上方草稿区复制或点「另存为新笔记」");
    }
  }

  async function handleSaveLiveDraftAsNew() {
    const d = detail();
    const submittedText = draft();
    if (!d || !submittedText.trim() || saving()) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    setSaving(true);
    try {
      const created = await captureNote(submittedText);
      if (!isCurrentView(seq, noteId)) {
        const stored = readStoredDraft(noteId);
        if (stored && stored.md === submittedText) writeStoredDraft(noteId, null);
        void props.onRefreshGlobal();
        return;
      }
      // If user kept typing while slow POST /api/notes was in flight, NEVER navigate away
      // or exit edit mode and discard their newer edits!
      if (draft() !== submittedText) {
        props.onToast("旧快照已另存为新笔记，编辑区完整保留了你的最新输入");
        void props.onRefreshGlobal();
        return;
      }
      setConflictNotice(null);
      setEditing(false);
      setDraftBaseRev(null);
      writeStoredDraft(noteId, null);
      await props.onRefreshGlobal();
      if (!isCurrentView(seq, noteId)) return;
      props.onToast("当前最新内容已另存为新笔记");
      props.onOpenNote(created.note_id);
    } catch (err) {
      if (isCurrentView(seq, noteId)) props.onToast(`另存失败：${(err as Error).message}`);
    } finally {
      if (isCurrentView(seq, noteId)) setSaving(false);
    }
  }

  async function handlePaste(e: ClipboardEvent) {
    const items = e.clipboardData?.items;
    const d = detail();
    if (!items || !d) return;
    const seq = viewSeq;
    const noteId = d.note.id;
    for (const it of items) {
      if (it.type.startsWith("image/")) {
        const file = it.getAsFile();
        if (!file) continue;
        e.preventDefault();
        try {
          const up = await uploadImageAsset(file);
          if (!isCurrentView(seq, noteId)) return;
          updateDraft(`${draft()}\n![截图](${up.url})`);
          props.onToast("图片已上传并插入");
        } catch (err) {
          if (isCurrentView(seq, noteId)) props.onToast(`图片上传失败：${(err as Error).message}`);
        }
        return;
      }
    }
  }

  function handleProseClick(e: MouseEvent) {
    const el = (e.target as HTMLElement | null)?.closest("[data-wikilink]") as HTMLElement | null;
    if (el) {
      e.preventDefault();
      const target = el.dataset.wikilink;
      if (target) props.onSearchWiki(target);
    }
  }

  return (
    <div>
      <Show when={loading()}>
        <div class="empty-state">加载中…</div>
      </Show>
      <Show when={!loading() && error()}>
        <div class="empty-state">
          无法加载笔记：{error()}
          <div style={{ "margin-top": "12px" }}>
            <button class="btn" onClick={props.onBack}>
              返回首页
            </button>
          </div>
        </div>
      </Show>
      <Show when={!loading() && detail()}>
        {(d) => (
          <>
            <div class="note-toolbar">
              <div class="note-actions">
                <button class="btn btn-sm" onClick={props.onBack}>
                  ← 返回
                </button>
                <span class="pill">rev {d().note.rev}</span>
                <span class="pill">{d().note.origin}</span>
                <Show when={d().offline}>
                  <span class="pill pill-amber" data-testid="offline-note-badge">离线缓存</span>
                </Show>
                <span style={{ "font-size": "12px", color: "var(--text-3)" }}>
                  {formatRelativeTime(d().note.updated_at)}
                </span>
              </div>

              <div class="note-actions">
                <Show
                  when={editing()}
                  fallback={
                    <>
                      <button class="btn btn-sm btn-primary" data-testid="edit-note-btn" onClick={() => setEditing(true)}>
                        编辑 (E)
                      </button>
                      <Show when={d().note.rev > 0}>
                        <button class="btn btn-sm" onClick={() => void handlePin()}>
                          {d().note.pinned ? "取消置顶" : "置顶"}
                        </button>
                        <Show when={props.exporterAvailable}>
                          <a
                            class="btn btn-sm"
                            href={withBase(`/api/notes/${encodeURIComponent(d().note.id)}/export?format=docx`)}
                            download={`${d().note.id}.docx`}
                          >
                            导 Word
                          </a>
                          <a
                            class="btn btn-sm"
                            href={withBase(`/api/notes/${encodeURIComponent(d().note.id)}/export?format=pdf`)}
                            download={`${d().note.id}.pdf`}
                          >
                            导 PDF
                          </a>
                        </Show>
                        <button class="btn btn-sm btn-danger" onClick={() => void handleDelete()}>
                          删除
                        </button>
                      </Show>
                    </>
                  }
                >
                  <button
                    class="btn btn-sm btn-primary"
                    data-testid="save-note-btn"
                    disabled={saving()}
                    onClick={() => void handleSave()}
                  >
                    {saving() ? "保存中…" : "保存 (⌘S)"}
                  </button>
                  <button
                    class="btn btn-sm"
                    onClick={() => {
                      writeStoredDraft(d().note.id, null);
                      setDraftBaseRev(null);
                      setDraft(d().note.md);
                      setConflictNotice(null);
                      setEditing(false);
                    }}
                  >
                    取消
                  </button>
                </Show>
              </div>
            </div>

            <Show when={d().pendingOp}>
              {(op) => {
                const isConflictDraft = () => d().note.rev > 0 && op().md !== d().note.md;
                return (
                  <div
                    class="panel-card"
                    data-testid="pending-op-banner"
                    style={{ "margin-bottom": "16px", "border-color": "var(--amber)", display: "flex", "flex-direction": "column", gap: "10px" }}
                  >
                    <div style={{ display: "flex", "justify-content": "space-between", "align-items": "center", gap: "12px", "flex-wrap": "wrap" }}>
                      <div style={{ "font-size": "13.5px" }}>
                        <strong>{isConflictDraft() ? "本地离线草稿与服务端同 ID 正文冲突（已安全保留）" : "尚未同步到服务端"}</strong>
                        <Show when={op().last_error}>
                          <div style={{ color: "var(--red)", "font-size": "12.5px", "margin-top": "2px" }}>
                            上次同步报错：{op().last_error}
                          </div>
                        </Show>
                      </div>
                      <div class="note-actions">
                        <Show
                          when={isConflictDraft()}
                          fallback={
                            <button class="btn btn-sm btn-primary" data-testid="retry-pending-btn" onClick={() => void handleRetryPending()}>
                              重试同步
                            </button>
                          }
                        >
                          <button class="btn btn-sm btn-primary" data-testid="save-pending-as-new-btn" disabled={saving()} onClick={() => void handleSavePendingAsNew()}>
                            另存为新笔记
                          </button>
                          <button class="btn btn-sm" data-testid="copy-pending-btn" onClick={() => void handleCopyPending()}>
                            复制草稿
                          </button>
                        </Show>
                        <button class="btn btn-sm btn-danger" data-testid="discard-pending-btn" disabled={saving()} onClick={() => void handleDiscardPending()}>
                          {isConflictDraft() ? "丢弃本地草稿" : "清理此条"}
                        </button>
                      </div>
                    </div>
                    <Show when={isConflictDraft()}>
                      <pre
                        data-testid="pending-draft-preview"
                        style={{
                          margin: 0,
                          padding: "10px 12px",
                          "border-radius": "8px",
                          background: "var(--surface-2)",
                          border: "1px solid var(--border)",
                          "font-size": "12.5px",
                          "white-space": "pre-wrap",
                          "word-break": "break-word",
                          "max-height": "220px",
                          overflow: "auto",
                        }}
                      >
                        {op().md}
                      </pre>
                    </Show>
                  </div>
                );
              }}
            </Show>

            <Show when={editing() && conflictNotice()}>
              {(cn) => (
                <div
                  class="panel-card"
                  data-testid="conflict-preserve-banner"
                  style={{ "margin-bottom": "16px", "border-color": "var(--amber)", display: "flex", "justify-content": "space-between", "align-items": "center", gap: "12px", "flex-wrap": "wrap" }}
                >
                  <div style={{ "font-size": "13px" }}>
                    <strong>检测到并发修改（服务端已更新至 rev {cn().currentRev ?? "?"}）</strong>
                    <div style={{ color: "var(--text-2)", "margin-top": "2px" }}>
                      上一次提交的旧快照已转入「提案审批箱」，编辑区已完整保留你后续输入的新内容。再按一次 ⌘S 可将当前完整内容一并转入提案箱，或另存为新笔记。
                    </div>
                  </div>
                  <div class="note-actions">
                    <button class="btn btn-sm btn-primary" data-testid="conflict-resave-btn" disabled={saving()} onClick={() => void handleSave()}>
                      完整内容入提案箱
                    </button>
                    <button class="btn btn-sm" data-testid="conflict-save-new-btn" disabled={saving()} onClick={() => void handleSaveLiveDraftAsNew()}>
                      另存为新笔记
                    </button>
                    <button
                      class="btn btn-sm"
                      data-testid="conflict-goto-proposals-btn"
                      onClick={() => {
                        if (draft() !== d().note.md && !window.confirm("编辑区仍有未提交内容，确定离开前往提案箱吗？")) return;
                        props.onOpenProposals();
                      }}
                    >
                      查看提案箱
                    </button>
                  </div>
                </div>
              )}
            </Show>

            <Show
              when={editing()}
              fallback={(() => {
                const rendered = createMemo(() => renderMarkdownWithToc(d().note.md));
                const meta = createMemo(() => extractNoteMeta(d().note.md));
                const hasMeta = () =>
                  Boolean(meta().source_room || meta().source_sender || meta().source_host || meta().source_path);
                return (
                  <>
                    <Show when={hasMeta()}>
                      <div class="note-source-strip" data-testid="note-source-strip">
                        <Show when={meta().source_room}>
                          <span class="pill">房间：{meta().source_room}</span>
                        </Show>
                        <Show when={meta().source_sender}>
                          <span class="pill">发言：{meta().source_sender}</span>
                        </Show>
                        <Show when={meta().source_host}>
                          <span class="pill">主机：{meta().source_host}</span>
                        </Show>
                        <Show when={meta().source_path}>
                          <span class="pill note-source-path" title={meta().source_path}>{meta().source_path}</span>
                        </Show>
                      </div>
                    </Show>
                    <Show when={rendered().headings.length >= 2}>
                      <details class="note-toc" data-testid="note-toc" open>
                        <summary class="note-toc-summary">目录 ({rendered().headings.length})</summary>
                        <nav class="note-toc-list" aria-label="文档目录">
                          <For each={rendered().headings}>
                            {(h) => (
                              <a
                                class={`note-toc-item level-${h.level}`}
                                href={`#${h.id}`}
                                onClick={(e) => {
                                  e.preventDefault();
                                  document.getElementById(h.id)?.scrollIntoView({ behavior: "smooth", block: "start" });
                                }}
                              >
                                {h.text}
                              </a>
                            )}
                          </For>
                        </nav>
                      </details>
                    </Show>
                    <article
                      class="prose"
                      data-testid="note-prose"
                      onClick={handleProseClick}
                      innerHTML={rendered().html}
                    />
                  </>
                );
              })()}
            >
              <textarea
                class="editor-textarea"
                data-testid="note-editor"
                value={draft()}
                onInput={(e) => updateDraft(e.currentTarget.value)}
                onPaste={handlePaste}
              />
            </Show>

            <div class="meta-drawer">
              <div class="panel-card">
                <div class="section-title" style={{ "margin-bottom": "8px" }}>
                  反向链接 ({d().backlinks.length})
                </div>
                <Show
                  when={d().backlinks.length > 0}
                  fallback={<div style={{ "font-size": "13px", color: "var(--text-3)" }}>暂无其他笔记引用此篇</div>}
                >
                  <ul class="item-list">
                    <For each={d().backlinks}>
                      {(bl) => (
                        <li>
                          <button class="item-note-link" style={{ color: "var(--accent)", "font-size": "13.5px" }} onClick={() => props.onOpenNote(bl.from_id)}>
                            [[{bl.from_title}]]
                          </button>
                        </li>
                      )}
                    </For>
                  </ul>
                </Show>
              </div>

              <div class="panel-card">
                <div class="section-title" style={{ "margin-bottom": "8px" }}>
                  修改历史 ({d().revisions.length})
                </div>
                <ul class="item-list">
                  <For each={d().revisions.slice(0, 8)}>
                    {(rev) => (
                      <li class="item-row" style={{ "justify-content": "space-between", "font-size": "12.5px" }}>
                        <span>
                          <strong>rev {rev.rev}</strong> · {rev.origin}
                        </span>
                        <span style={{ color: "var(--text-3)" }}>{formatRelativeTime(rev.created_at)}</span>
                      </li>
                    )}
                  </For>
                </ul>
              </div>
            </div>
          </>
        )}
      </Show>
    </div>
  );
}
