import { newULID } from "./ulid";
import { withBase } from "./base";
import {
  type PendingCaptureOp,
  applyCachedChangesPage,
  completePendingCapture,
  deleteCachedNote,
  deletePendingOpOnly,
  discardPendingCapture,
  getCachedNote,
  getPendingOpByNoteID,
  getSyncCursor,
  listPendingOps,
  putCachedNote,
  reconcilePinnedIDs,
  replacePendingOpID,
  stagePendingCapture,
  updatePendingOpError,
} from "./localdb";

export type { PendingCaptureOp };

export interface Note {
  id: string;
  rev: number;
  seq: number;
  title: string;
  md: string;
  origin: string;
  pinned: boolean;
  updated_at: number;
}

export interface NoteSummary {
  id: string;
  rev: number;
  seq: number;
  title: string;
  snippet: string;
  origin: string;
  pinned: boolean;
  updated_at: number;
  pending?: boolean;
  syncError?: string;
}

export interface Backlink {
  from_id: string;
  from_title: string;
  updated_at: number;
}

export interface Revision {
  note_id: string;
  rev: number;
  seq: number;
  md: string | null;
  origin: string;
  created_at: number;
}

export interface NoteDetail {
  note: Note;
  backlinks: Backlink[];
  revisions: Revision[];
  offline?: boolean;
  pendingOp?: PendingCaptureOp;
}

export interface SearchHit {
  id: string;
  rev: number;
  title: string;
  snippet: string;
  origin: string;
  updated_at: number;
  score: number;
  local?: boolean;
}

export interface ItemRow {
  note_id: string;
  note_title: string;
  line_no: number;
  kind: "todo" | "done" | "decision";
  text: string;
  updated_at: number;
}

export interface ProposalItemDiff {
  note_id: string;
  title: string;
  base_rev: number;
  current_rev: number;
  stale: boolean;
  before_md: string | null;
  after_md: string | null;
}

export interface Proposal {
  id: string;
  origin: string;
  reason: string;
  status: "pending" | "accepted" | "rejected";
  commit_seq?: number;
  undone_seq?: number;
  created_at: number;
  rejected_at?: number;
  items: ProposalItemDiff[];
}

export interface HealthInfo {
  ok: boolean;
  sqlite_version: string;
  exporter_available: boolean;
  latest_seq: number;
  auth_required: boolean;
  remote_agent?: boolean;
}

export interface FlushResult {
  flushed: number;
  remaining: number;
  failed: number;
  unauthorized?: boolean;
}

export function deriveLocalTitle(md: string): string {
  const lines = md.replace(/\r\n/g, "\n").split("\n");
  let idx = 0;
  if (lines[0]?.trim() === "---") {
    for (let i = 1; i < lines.length; i++) {
      const line = lines[i];
      if (line.trim() === "---" || line.trim() === "...") {
        idx = i + 1;
        break;
      }
      // Top-level unindented title: field in YAML frontmatter
      if (line.length > 0 && line[0] !== " " && line[0] !== "\t" && /^title:/i.test(line)) {
        const val = line.slice(6).trim().replace(/\s+#.*$/, "").replace(/^["']|["']$/g, "").trim();
        if (val) return val.slice(0, 80);
      }
    }
  }
  for (let i = idx; i < lines.length; i++) {
    const t = lines[i].trim();
    if (!t || t === "---") continue;
    return t.replace(/^#+\s*/, "").slice(0, 80) || "无标题笔记";
  }
  return "无标题笔记";
}

async function reqJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const method = (init?.method ?? "GET").toUpperCase();
  const isFormData = init?.body instanceof FormData;
  const needsJSONHeader = !isFormData && (init?.body !== undefined || method === "POST" || method === "PUT");
  const resp = await fetch(withBase(url), {
    credentials: "same-origin",
    ...init,
    body: init?.body !== undefined ? init.body : method === "POST" || method === "PUT" ? "{}" : undefined,
    headers: {
      ...(needsJSONHeader ? { "Content-Type": "application/json" } : {}),
      ...(init?.headers ?? {}),
    },
  });
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok) {
    const err = new Error(data.error || `HTTP ${resp.status}`) as Error & { status?: number; body?: unknown };
    err.status = resp.status;
    err.body = data;
    throw err;
  }
  return data as T;
}

export async function fetchHealth(): Promise<HealthInfo> {
  return reqJSON<HealthInfo>("/health");
}

export async function loginToken(token: string): Promise<void> {
  await reqJSON("/api/auth/login", { method: "POST", body: JSON.stringify({ token }) });
}

export async function fetchNotes(limit = 60, kind: "all" | "human" | "doc" = "all"): Promise<NoteSummary[]> {
  const qs = kind !== "all" ? `limit=${limit}&kind=${kind}` : `limit=${limit}`;
  const res = await reqJSON<{ notes: NoteSummary[] }>(`/api/notes?${qs}`);
  return res.notes;
}

export async function fetchNote(id: string): Promise<NoteDetail> {
  const pendingOp = await getPendingOpByNoteID(id);
  try {
    const res = await reqJSON<NoteDetail>(`/api/notes/${encodeURIComponent(id)}`);
    await putCachedNote(res.note).catch(() => {});
    return pendingOp ? { ...res, pendingOp } : res;
  } catch (err) {
    const status = (err as { status?: number }).status;
    if (status === 401) throw err;
    // Always fall back to IndexedDB for pending/dead-letter captures even when online server returns 404!
    if (status !== 404 || pendingOp) {
      const cached = await getCachedNote(id);
      if (cached) {
        return {
          note: {
            id: cached.id,
            rev: cached.rev,
            seq: cached.seq,
            title: cached.title,
            md: cached.md,
            origin: cached.origin,
            pinned: cached.pinned,
            updated_at: cached.updated_at,
          },
          backlinks: [],
          revisions: [],
          offline: true,
          pendingOp,
        };
      }
      if (pendingOp) {
        return {
          note: {
            id: pendingOp.note_id,
            rev: 0,
            seq: 0,
            title: deriveLocalTitle(pendingOp.md),
            md: pendingOp.md,
            origin: pendingOp.origin,
            pinned: false,
            updated_at: pendingOp.created_at,
          },
          backlinks: [],
          revisions: [],
          offline: true,
          pendingOp,
        };
      }
    }
    throw err;
  }
}

export async function discardLocalPending(opID: string, noteID: string, preserveServerNote = false): Promise<void> {
  if (preserveServerNote) {
    await deletePendingOpOnly(opID);
    return;
  }
  await discardPendingCapture(opID, noteID);
}

export async function clearLocalPendingOpOnly(opID: string): Promise<void> {
  await deletePendingOpOnly(opID);
}

export async function completeLocalPending(opID: string, note: Note): Promise<void> {
  await completePendingCapture(opID, note);
}

// Write-ahead offline-safe capture using ONE immutable canonical payload across initial send and all retries.
export async function captureNote(md: string): Promise<{ note?: Note; offline?: boolean; note_id: string }> {
  const note_id = newULID();
  const op_id = newULID();
  const nowSec = Math.floor(Date.now() / 1000);
  const op: PendingCaptureOp = {
    op_id,
    note_id,
    md,
    origin: "human:web",
    append: false,
    created_at: nowSec,
  };
  const preview = {
    id: note_id,
    rev: 0,
    seq: 0,
    title: deriveLocalTitle(md),
    md,
    origin: op.origin,
    pinned: false,
    updated_at: nowSec,
    pending: true,
  };

  let stagedLocally = false;
  let localStageErr: unknown = null;
  try {
    await stagePendingCapture(op, preview);
    stagedLocally = true;
  } catch (err) {
    localStageErr = err;
    if (!navigator.onLine) {
      throw new Error(`本地离线存储失败（${(err as Error).message || "存储空间不足"}），内容未清空`);
    }
  }

  if (!navigator.onLine) {
    return { offline: true, note_id };
  }

  try {
    const res = await reqJSON<{ note: Note }>("/api/notes", {
      method: "POST",
      body: JSON.stringify({
        note_id: op.note_id,
        op_id: op.op_id,
        md: op.md,
        origin: op.origin,
        append: op.append,
      }),
    });
    if (stagedLocally) {
      await completePendingCapture(op.op_id, res.note).catch(() => {});
    } else {
      await putCachedNote(res.note).catch(() => {});
    }
    return { note: res.note, note_id };
  } catch (err) {
    const status = (err as { status?: number }).status;
    if ((!status || status >= 500) && stagedLocally) {
      if (status && status >= 500) {
        await updatePendingOpError(op, (err as Error).message).catch(() => {});
      }
      return { offline: true, note_id };
    }
    // Synchronous 4xx rejection while online: the draft remains intact in the textarea,
    // so clean up the transient write-ahead pending_op to avoid a phantom dead-letter row.
    if (status && status >= 400 && status < 500 && stagedLocally) {
      await discardPendingCapture(op.op_id, op.note_id).catch(() => {});
    }
    if (!stagedLocally && localStageErr) {
      throw new Error(`网络保存失败且本地离线存储不可用，内容未清空`);
    }
    throw err;
  }
}

export async function flushOfflineQueue(): Promise<FlushResult> {
  const ops = await listPendingOps();
  let flushed = 0;
  let failed = 0;
  let unauthorized = false;

  for (const op of ops) {
    if (!navigator.onLine) break;
    // Normalize legacy pre-cfea10b ops missing append or using legacy "human:offline" origin
    const normalizedAppend = Boolean(op.append);
    const normalizedOrigin = op.origin || "human:web";

    try {
      const res = await reqJSON<{ note: Note }>("/api/notes", {
        method: "POST",
        body: JSON.stringify({
          note_id: op.note_id,
          op_id: op.op_id,
          md: op.md,
          origin: normalizedOrigin,
          append: normalizedAppend,
        }),
      });
      await completePendingCapture(op.op_id, res.note);
      flushed++;
    } catch (err) {
      const status = (err as { status?: number }).status;
      // Expired session -> stop immediately so UI prompts re-login cleanly without poisoning ops
      if (status === 401) {
        unauthorized = true;
        break;
      }
      // Genuine offline / transport failure -> stop trying remaining items until online
      if (!status) {
        break;
      }
      // Legacy upgrade compatibility:
      // Only treat 409 as already-synced when the server's note body matches op.md EXACTLY.
      // If server holds different content under the same note_id, preserve the offline draft!
      if (status === 409) {
        try {
          const existing = await reqJSON<NoteDetail>(`/api/notes/${encodeURIComponent(op.note_id)}`);
          if (existing.note && existing.note.md === op.md) {
            await completePendingCapture(op.op_id, existing.note);
            flushed++;
            continue;
          }
          // Server has different content under the same note_id: NEVER discard local draft!
          failed++;
          await updatePendingOpError(op, "与服务端同 ID 笔记内容不一致，已保留本地草稿防止覆盖").catch(() => {});
          continue;
        } catch (probeErr) {
          const probeStatus = (probeErr as { status?: number }).status;
          if (probeStatus === 401) {
            unauthorized = true;
            break;
          }
          if (!probeStatus) {
            break;
          }
          if (probeStatus === 404) {
            // Note never reached server; re-mint op_id and retry once cleanly
            const upgraded: PendingCaptureOp = {
              ...op,
              op_id: newULID(),
              origin: "human:web",
              append: false,
            };
            await replacePendingOpID(op.op_id, upgraded).catch(() => {});
            try {
              const res2 = await reqJSON<{ note: Note }>("/api/notes", {
                method: "POST",
                body: JSON.stringify({
                  note_id: upgraded.note_id,
                  op_id: upgraded.op_id,
                  md: upgraded.md,
                  origin: upgraded.origin,
                  append: upgraded.append,
                }),
              });
              await completePendingCapture(upgraded.op_id, res2.note);
              flushed++;
              continue;
            } catch (err2) {
              const retryStatus = (err2 as { status?: number }).status;
              if (retryStatus === 401) {
                unauthorized = true;
                break;
              }
              if (!retryStatus) {
                break;
              }
              failed++;
              await updatePendingOpError(upgraded, (err2 as Error).message).catch(() => {});
              continue;
            }
          }
        }
      }
      // Single failing item (4xx OR persistent 5xx) MUST NOT block subsequent queued notes!
      failed++;
      await updatePendingOpError(op, (err as Error).message).catch(() => {});
      continue;
    }
  }

  const remaining = (await listPendingOps()).length;
  return { flushed, remaining, failed, unauthorized };
}

export async function syncLocalCache(): Promise<number> {
  let cursor = await getSyncCursor();
  let latestSeq = cursor.seq;
  let lastPinnedIDs: string[] | undefined;

  for (let guard = 0; guard < 100; guard++) {
    const qs = new URLSearchParams({
      since_seq: String(cursor.seq),
      after_id: cursor.after_id,
      limit: "500",
    });
    const res = await reqJSON<{
      changes: Array<{
        id: string;
        rev: number;
        seq: number;
        title?: string;
        md?: string;
        origin: string;
        deleted: boolean;
        pinned: boolean;
        updated_at: number;
      }>;
      latest_seq: number;
      next_seq: number;
      next_after_id: string;
      has_more: boolean;
      pinned_ids?: string[];
    }>(`/api/changes?${qs.toString()}`);

    latestSeq = res.latest_seq;
    if (Array.isArray(res.pinned_ids)) {
      lastPinnedIDs = res.pinned_ids;
    }
    if (res.changes.length > 0) {
      const nextCursor = { seq: res.next_seq, after_id: res.next_after_id };
      await applyCachedChangesPage(res.changes, nextCursor);
      cursor = nextCursor;
    }
    if (!res.has_more) break;
  }

  if (lastPinnedIDs) {
    await reconcilePinnedIDs(lastPinnedIDs).catch(() => {});
  }
  return latestSeq;
}

export interface SaveNoteResult {
  note?: Note;
  conflict?: boolean;
  proposal_id?: string;
  current_rev?: number;
  current_md?: string;
}

export async function saveNote(id: string, baseRev: number, md: string): Promise<SaveNoteResult> {
  const resp = await fetch(withBase(`/api/notes/${encodeURIComponent(id)}`), {
    method: "PUT",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      op_id: newULID(),
      base_rev: baseRev,
      md,
      origin: "human:web",
      conflict_to_proposal: true,
    }),
  });
  const data = (await resp.json().catch(() => ({}))) as SaveNoteResult & { error?: string };
  if (resp.status === 409 && data.conflict) {
    return data;
  }
  if (!resp.ok) {
    throw new Error(data.error || `HTTP ${resp.status}`);
  }
  if (data.note) {
    await putCachedNote(data.note).catch(() => {});
  }
  return data;
}

export async function deleteNote(id: string, baseRev: number): Promise<void> {
  await reqJSON(`/api/notes/${encodeURIComponent(id)}?base_rev=${baseRev}&op_id=${newULID()}`, {
    method: "DELETE",
  });
  await deleteCachedNote(id).catch(() => {});
}

export async function togglePin(id: string, pinned: boolean): Promise<void> {
  await reqJSON(`/api/notes/${encodeURIComponent(id)}/pin`, {
    method: "POST",
    body: JSON.stringify({ pinned }),
  });
}

export async function fetchItems(kind = "", limit = 50): Promise<ItemRow[]> {
  const q = kind ? `?kind=${encodeURIComponent(kind)}&limit=${limit}` : `?limit=${limit}`;
  const res = await reqJSON<{ items: ItemRow[] }>(`/api/items${q}`);
  return res.items;
}

export async function toggleTodoItem(noteID: string, lineNo: number): Promise<Note> {
  const res = await reqJSON<{ note: Note }>(
    `/api/notes/${encodeURIComponent(noteID)}/items/${lineNo}/toggle`,
    { method: "POST", body: "{}" }
  );
  await putCachedNote(res.note).catch(() => {});
  return res.note;
}

export async function searchRemote(query: string, limit = 25): Promise<SearchHit[]> {
  const res = await reqJSON<{ hits: SearchHit[] }>(
    `/api/search?q=${encodeURIComponent(query)}&limit=${limit}`
  );
  return res.hits;
}

export async function fetchProposals(status = "all"): Promise<Proposal[]> {
  const res = await reqJSON<{ proposals: Proposal[] }>(
    `/api/proposals?status=${encodeURIComponent(status)}`
  );
  return res.proposals;
}

export async function approveProposal(id: string): Promise<{ approved: boolean; seq: number }> {
  return reqJSON(`/api/proposals/${encodeURIComponent(id)}/approve`, {
    method: "POST",
    body: JSON.stringify({ op_id: newULID() }),
  });
}

export async function rejectProposal(id: string): Promise<void> {
  await reqJSON(`/api/proposals/${encodeURIComponent(id)}/reject`, { method: "POST", body: "{}" });
}

export async function undoCommit(seq: number): Promise<{
  undone: boolean;
  seq?: number;
  proposal_id?: string;
  drifted_notes?: string[];
}> {
  return reqJSON(`/api/commits/${seq}/undo`, {
    method: "POST",
    body: JSON.stringify({ op_id: newULID() }),
  });
}

export async function uploadImageAsset(file: File): Promise<{ url: string }> {
  const fd = new FormData();
  fd.append("file", file);
  return reqJSON<{ url: string }>("/api/assets", { method: "POST", body: fd });
}
