export interface CachedNote {
  id: string;
  rev: number;
  seq: number;
  title: string;
  md: string;
  origin: string;
  pinned: boolean;
  updated_at: number;
  pending?: boolean;
}

export interface PendingCaptureOp {
  op_id: string;
  note_id: string;
  md: string;
  origin: string;
  append: boolean;
  created_at: number;
  last_error?: string;
}

export interface SyncCursor {
  seq: number;
  after_id: string;
}

const DB_NAME = "clee_local_v1";
const DB_VER = 1;

let cachedDBPromise: Promise<IDBDatabase> | null = null;

function openDB(): Promise<IDBDatabase> {
  if (cachedDBPromise) return cachedDBPromise;
  const p = new Promise<IDBDatabase>((resolve, reject) => {
    const req = indexedDB.open(DB_NAME, DB_VER);
    req.onupgradeneeded = () => {
      const db = req.result;
      if (!db.objectStoreNames.contains("notes")) {
        db.createObjectStore("notes", { keyPath: "id" });
      }
      if (!db.objectStoreNames.contains("pending_ops")) {
        db.createObjectStore("pending_ops", { keyPath: "op_id" });
      }
      if (!db.objectStoreNames.contains("meta")) {
        db.createObjectStore("meta", { keyPath: "key" });
      }
    };
    req.onsuccess = () => {
      const db = req.result;
      db.onclose = () => {
        if (cachedDBPromise === p) cachedDBPromise = null;
      };
      db.onversionchange = () => {
        db.close();
        if (cachedDBPromise === p) cachedDBPromise = null;
      };
      resolve(db);
    };
    req.onerror = () => {
      if (cachedDBPromise === p) cachedDBPromise = null;
      reject(req.error ?? new Error("IndexedDB open failed"));
    };
  });
  cachedDBPromise = p;
  return p;
}

async function readStore<T>(
  storeName: string,
  fn: (s: IDBObjectStore) => IDBRequest<T>
): Promise<T> {
  const db = await openDB();
  return new Promise((resolve, reject) => {
    const tx = db.transaction(storeName, "readonly");
    const req = fn(tx.objectStore(storeName));
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error ?? new Error("IndexedDB read failed"));
  });
}

// Writes MUST wait for tx.oncomplete and MUST propagate errors loudly (never silently swallow QuotaExceededError!)
async function writeStores(
  storeNames: string[],
  fn: (tx: IDBTransaction) => void
): Promise<void> {
  const db = await openDB();
  return new Promise<void>((resolve, reject) => {
    const tx = db.transaction(storeNames, "readwrite");
    tx.oncomplete = () => resolve();
    tx.onerror = () => reject(tx.error ?? new Error("IndexedDB write failed"));
    tx.onabort = () => reject(tx.error ?? new Error("IndexedDB transaction aborted"));
    try {
      fn(tx);
    } catch (err) {
      try {
        tx.abort();
      } catch {
        // ignore abort error
      }
      reject(err);
    }
  });
}

export async function getSyncCursor(): Promise<SyncCursor> {
  try {
    const row = await readStore<{ key: string; value: SyncCursor } | undefined>("meta", (s) =>
      s.get("sync_cursor")
    );
    if (row?.value && typeof row.value.seq === "number") {
      return { seq: row.value.seq, after_id: row.value.after_id ?? "" };
    }
    return { seq: 0, after_id: "" };
  } catch {
    return { seq: 0, after_id: "" };
  }
}

export async function applyCachedChangesPage(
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
  }>,
  nextCursor: SyncCursor
): Promise<void> {
  await writeStores(["notes", "meta"], (tx) => {
    const ns = tx.objectStore("notes");
    for (const ch of changes) {
      if (ch.deleted) {
        ns.delete(ch.id);
      } else {
        ns.put({
          id: ch.id,
          rev: ch.rev,
          seq: ch.seq,
          title: ch.title ?? "无标题笔记",
          md: ch.md ?? "",
          origin: ch.origin,
          pinned: ch.pinned,
          updated_at: ch.updated_at,
        } satisfies CachedNote);
      }
    }
    tx.objectStore("meta").put({ key: "sync_cursor", value: nextCursor });
  });
}

export async function reconcilePinnedIDs(pinnedIDs: string[]): Promise<void> {
  const pinnedSet = new Set(pinnedIDs);
  const all = await getAllCachedNotes();
  const changed = all.filter((n) => !n.pending && n.pinned !== pinnedSet.has(n.id));
  if (changed.length === 0) return;
  await writeStores(["notes"], (tx) => {
    const ns = tx.objectStore("notes");
    for (const n of changed) {
      ns.put({ ...n, pinned: pinnedSet.has(n.id) });
    }
  });
}

export async function putCachedNote(note: CachedNote): Promise<void> {
  await writeStores(["notes"], (tx) => {
    tx.objectStore("notes").put(note);
  });
}

export async function getCachedNote(id: string): Promise<CachedNote | undefined> {
  try {
    return await readStore<CachedNote | undefined>("notes", (s) => s.get(id));
  } catch {
    return undefined;
  }
}

export async function deleteCachedNote(id: string): Promise<void> {
  await writeStores(["notes"], (tx) => {
    tx.objectStore("notes").delete(id);
  });
}

export async function getAllCachedNotes(): Promise<CachedNote[]> {
  try {
    const all = await readStore<CachedNote[]>("notes", (s) => s.getAll());
    return all.sort((a, b) => Number(b.pinned) - Number(a.pinned) || b.updated_at - a.updated_at);
  } catch {
    return [];
  }
}

// Atomically persists BOTH the pending retry op AND the local cached note preview.
export async function stagePendingCapture(op: PendingCaptureOp, cachedNote: CachedNote): Promise<void> {
  await writeStores(["pending_ops", "notes"], (tx) => {
    tx.objectStore("pending_ops").put(op);
    tx.objectStore("notes").put(cachedNote);
  });
}

export async function updatePendingOpError(op: PendingCaptureOp, errMsg: string): Promise<void> {
  await writeStores(["pending_ops"], (tx) => {
    tx.objectStore("pending_ops").put({ ...op, last_error: errMsg });
  });
}

export async function replacePendingOpID(oldOpID: string, updated: PendingCaptureOp): Promise<void> {
  await writeStores(["pending_ops"], (tx) => {
    const s = tx.objectStore("pending_ops");
    s.delete(oldOpID);
    s.put(updated);
  });
}

export async function completePendingCapture(opID: string, serverNote: CachedNote): Promise<void> {
  await writeStores(["pending_ops", "notes"], (tx) => {
    tx.objectStore("pending_ops").delete(opID);
    tx.objectStore("notes").put(serverNote);
  });
}

export async function discardPendingCapture(opID: string, noteID: string): Promise<void> {
  await writeStores(["pending_ops", "notes"], (tx) => {
    tx.objectStore("pending_ops").delete(opID);
    tx.objectStore("notes").delete(noteID);
  });
}

// Deletes ONLY the pending_ops entry without touching the cached server note under the same note_id
// (used when resolving or discarding a conflicting 409 offline draft while keeping the server note).
export async function deletePendingOpOnly(opID: string): Promise<void> {
  await writeStores(["pending_ops"], (tx) => {
    tx.objectStore("pending_ops").delete(opID);
  });
}

export async function listPendingOps(): Promise<PendingCaptureOp[]> {
  try {
    const ops = await readStore<PendingCaptureOp[]>("pending_ops", (s) => s.getAll());
    return ops.sort((a, b) => a.created_at - b.created_at);
  } catch {
    return [];
  }
}

export async function getPendingOpByNoteID(noteID: string): Promise<PendingCaptureOp | undefined> {
  const ops = await listPendingOps();
  return ops.find((op) => op.note_id === noteID);
}

export async function searchLocalNotes(query: string, limit = 20): Promise<CachedNote[]> {
  const terms = query.trim().toLowerCase().split(/\s+/).filter(Boolean);
  if (terms.length === 0) return [];
  const all = await getAllCachedNotes();
  const matched: CachedNote[] = [];
  for (const n of all) {
    const hay = `${n.title}\n${n.md}`.toLowerCase();
    if (terms.every((t) => hay.includes(t))) {
      matched.push(n);
      if (matched.length >= limit) break;
    }
  }
  return matched;
}
