import { For, Show, createEffect, createSignal, onMount } from "solid-js";
import { type SearchHit, searchRemote } from "../api";
import { searchLocalNotes } from "../localdb";
import { formatRelativeTime } from "../markdown";

interface Props {
  initialQuery?: string;
  onClose: () => void;
  onSelect: (id: string) => void;
}

export function SearchModal(props: Props) {
  const [query, setQuery] = createSignal(props.initialQuery ?? "");
  const [hits, setHits] = createSignal<SearchHit[]>([]);
  const [sel, setSel] = createSignal(0);
  const [sourceLabel, setSourceLabel] = createSignal("CJK FTS5");
  let inputRef: HTMLInputElement | undefined;
  let reqSeq = 0;

  onMount(() => {
    inputRef?.focus();
    inputRef?.select();
  });

  createEffect(() => {
    const q = query().trim();
    const mySeq = ++reqSeq;
    setSel(0);
    if (!q) {
      setHits([]);
      setSourceLabel("输入任意中英文关键词");
      return;
    }

    // 1. Instant 0ms local IndexedDB cache hit
    void searchLocalNotes(q, 15).then((localRows) => {
      if (mySeq !== reqSeq || localRows.length === 0) return;
      setHits(
        localRows.map((n) => ({
          id: n.id,
          rev: n.rev,
          title: n.title,
          snippet: n.md.replace(/\s+/g, " ").slice(0, 120),
          origin: n.origin,
          updated_at: n.updated_at,
          score: 0,
          local: true,
        }))
      );
      setSourceLabel("本地缓存 0ms");
    });

    // 2. Authoritative server CJK-spaced FTS5 BM25 ranked search
    void searchRemote(q, 25)
      .then((remoteHits) => {
        if (mySeq !== reqSeq) return;
        setHits(remoteHits);
        setSourceLabel(`SQLite CJK FTS5 · ${remoteHits.length} 条`);
      })
      .catch(() => {
        if (mySeq === reqSeq) setSourceLabel("离线本地缓存");
      });
  });

  function onKeyDown(e: KeyboardEvent) {
    if (e.key === "Escape") {
      e.preventDefault();
      props.onClose();
    } else if (e.key === "ArrowDown") {
      e.preventDefault();
      setSel((i) => Math.min(i + 1, Math.max(0, hits().length - 1)));
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      setSel((i) => Math.max(0, i - 1));
    } else if (e.key === "Enter" && hits()[sel()]) {
      e.preventDefault();
      props.onSelect(hits()[sel()].id);
    }
  }

  return (
    <div
      class="modal-backdrop"
      data-testid="search-modal"
      onClick={(e) => {
        if (e.target === e.currentTarget) props.onClose();
      }}
    >
      <div class="modal-panel">
        <div class="modal-input-wrap">
          <input
            ref={inputRef}
            class="modal-input"
            data-testid="search-input"
            placeholder="搜中文词（支持单字/双字/中英混排）…"
            value={query()}
            onInput={(e) => setQuery(e.currentTarget.value)}
            onKeyDown={onKeyDown}
          />
          <span class="kbd">ESC</span>
        </div>
        <div class="modal-results">
          <Show
            when={hits().length > 0}
            fallback={
              <div class="empty-state">
                {query().trim() ? "没有匹配的笔记" : "按 ↑↓ 选择，Enter 打开，支持中英文瞬时检索"}
              </div>
            }
          >
            <For each={hits()}>
              {(h, idx) => (
                <button
                  class={`modal-item ${idx() === sel() ? "selected" : ""}`}
                  data-testid={`search-hit-${h.id}`}
                  onClick={() => props.onSelect(h.id)}
                  onMouseEnter={() => setSel(idx())}
                >
                  <div class="note-row-head">
                    <span class="note-row-title">{h.title}</span>
                    <span class="note-row-meta">{formatRelativeTime(h.updated_at)}</span>
                  </div>
                  <span class="note-row-snippet">{h.snippet}</span>
                </button>
              )}
            </For>
          </Show>
        </div>
        <div class="modal-footer">
          <span>{sourceLabel()}</span>
          <span>
            <span class="kbd">↑</span> <span class="kbd">↓</span> 移动 · <span class="kbd">↵</span> 打开
          </span>
        </div>
      </div>
    </div>
  );
}
