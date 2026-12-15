import { For, Show, createSignal, onCleanup, onMount } from "solid-js";
import {
  type ItemRow,
  type NoteSummary,
  captureNote,
  toggleTodoItem,
  uploadImageAsset,
} from "../api";
import { formatRelativeTime } from "../markdown";

interface Props {
  notes: NoteSummary[];
  humanNotes: NoteSummary[];
  agentNotes: NoteSummary[];
  items: ItemRow[];
  onOpenNote: (id: string) => void;
  onRefresh: () => Promise<void>;
  onToast: (msg: string) => void;
}

const CAPTURE_DRAFT_KEY = "clee_capture_draft";
const LEGACY_CAPTURE_DRAFT_KEY = "clee_draft:__capture__";
let captureDraftEpoch = 0;

type StreamFilter = "all" | "agent" | "mine";

function isAgentReport(n: NoteSummary): boolean {
  // Strictly classify by doc-* namespace so human notes whose latest revision came
  // from an approved agent proposal stay in "我的随记".
  return n.id.startsWith("doc-");
}

function formatAgentBadge(n: NoteSummary): string | null {
  if (!isAgentReport(n)) return null;
  const origin = (n.origin || "").trim();
  const m = origin.match(/^agent:([^@]+)(?:@(.+))?$/);
  if (m) {
    const src = m[1];
    const host = m[2];
    if (src === "watch" || src === "auto" || src === "cli") {
      return host ? `报告 · ${host}` : "Agent 报告";
    }
    return host ? `${src} · ${host}` : src;
  }
  return "Agent 报告";
}

function readCaptureDraft(): string {
  try {
    const cur = window.sessionStorage.getItem(CAPTURE_DRAFT_KEY);
    if (cur !== null) return cur;
    const legacy = window.sessionStorage.getItem(LEGACY_CAPTURE_DRAFT_KEY);
    if (legacy !== null) {
      window.sessionStorage.setItem(CAPTURE_DRAFT_KEY, legacy);
      window.sessionStorage.removeItem(LEGACY_CAPTURE_DRAFT_KEY);
      return legacy;
    }
    return "";
  } catch {
    return "";
  }
}

function writeCaptureDraft(value: string): void {
  captureDraftEpoch += 1;
  try {
    window.sessionStorage.removeItem(LEGACY_CAPTURE_DRAFT_KEY);
    if (!value) {
      window.sessionStorage.removeItem(CAPTURE_DRAFT_KEY);
    } else {
      window.sessionStorage.setItem(CAPTURE_DRAFT_KEY, value);
    }
  } catch {
    // ignore storage errors
  }
}

export function CaptureTodayView(props: Props) {
  const [draft, setDraft] = createSignal(readCaptureDraft());
  const [saving, setSaving] = createSignal(false);
  const [streamFilter, setStreamFilter] = createSignal<StreamFilter>("all");
  let textareaRef: HTMLTextAreaElement | undefined;
  let mounted = true;

  onCleanup(() => {
    mounted = false;
  });

  function updateDraft(next: string | ((prev: string) => string)) {
    const val = typeof next === "function" ? next(draft()) : next;
    if (mounted) setDraft(val);
    writeCaptureDraft(val);
  }

  onMount(() => {
    textareaRef?.focus();
  });

  const todos = () => props.items.filter((i) => i.kind === "todo");
  const decisions = () => props.items.filter((i) => i.kind === "decision");
  const agentNotes = () => props.agentNotes;
  const myNotes = () => props.humanNotes;
  const visibleNotes = () => {
    const f = streamFilter();
    if (f === "agent") return agentNotes();
    if (f === "mine") return myNotes();
    return props.notes;
  };

  async function submitCapture() {
    const rawSubmitted = draft();
    if (!rawSubmitted.trim() || saving()) return;
    // Strip only leading blank newlines and trailing whitespace so intentional leading
    // Markdown indentation (e.g. 4-space code blocks) is preserved verbatim.
    const text = rawSubmitted.replace(/^(?:\r?\n)+/, "").replace(/[ \t\r\n]+$/, "");
    if (!text) return;
    setSaving(true);
    const submittedEpoch = captureDraftEpoch;
    try {
      const res = await captureNote(text);
      // Preserve ANY new input typed while a slow save was in flight:
      // - If still mounted, strip only the exact submitted prefix if user kept appending.
      // - If unmounted (e.g. user navigated away & remounted), ONLY clear storage if ZERO
      //   edits happened after submit (captureDraftEpoch === submittedEpoch); never truncate
      //   or overwrite a fresh draft typed after remounting!
      if (mounted) {
        const current = draft();
        let nextDraft = current;
        if (current === rawSubmitted) {
          nextDraft = "";
        } else if (current.startsWith(rawSubmitted)) {
          nextDraft = current.slice(rawSubmitted.length);
        }
        setDraft(nextDraft);
        writeCaptureDraft(nextDraft);
      } else if (captureDraftEpoch === submittedEpoch && readCaptureDraft() === rawSubmitted) {
        writeCaptureDraft("");
      }
      if (res.offline) {
        props.onToast("当前离线，已安全暂存本地队列，联网自动同步");
      } else {
        props.onToast("已保存");
      }
      await props.onRefresh();
      if (mounted) textareaRef?.focus();
    } catch (err) {
      if (mounted) props.onToast(`保存失败：${(err as Error).message}`);
    } finally {
      if (mounted) setSaving(false);
    }
  }

  async function handlePaste(e: ClipboardEvent) {
    const items = e.clipboardData?.items;
    if (!items) return;
    for (const it of items) {
      if (it.type.startsWith("image/")) {
        const file = it.getAsFile();
        if (!file) continue;
        e.preventDefault();
        try {
          const uploaded = await uploadImageAsset(file);
          if (!mounted) return;
          const snippet = `![截图](${uploaded.url})`;
          updateDraft((prev) => (prev ? `${prev}\n${snippet}` : snippet));
          props.onToast("图片已上传并插入");
        } catch (err) {
          if (mounted) props.onToast(`图片上传失败：${(err as Error).message}`);
        }
        return;
      }
    }
  }

  async function handleToggleTodo(it: ItemRow) {
    try {
      await toggleTodoItem(it.note_id, it.line_no);
      props.onToast("已完成待办");
      await props.onRefresh();
    } catch (err) {
      props.onToast(`操作失败：${(err as Error).message}`);
    }
  }

  return (
    <div>
      <section class="capture-card" aria-label="随手记">
        <textarea
          ref={textareaRef}
          class="capture-input"
          data-testid="capture-input"
          placeholder="随时记一条闪念、- [ ] 待办、或 #decision 决策…（支持直接粘贴截图，⌘/Ctrl + Enter 保存）"
          value={draft()}
          onInput={(e) => updateDraft(e.currentTarget.value)}
          onPaste={handlePaste}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
              e.preventDefault();
              void submitCapture();
            }
          }}
        />
        <div class="capture-footer">
          <span class="capture-hint">支持 Markdown · [[双链]] · - [ ] 待办 · #decision · 直接粘贴图片</span>
          <button
            class="btn btn-primary"
            data-testid="capture-submit"
            disabled={!draft().trim() || saving()}
            onClick={() => void submitCapture()}
          >
            {saving() ? "保存中…" : "记下来"}
          </button>
        </div>
      </section>

      <Show when={todos().length > 0 || decisions().length > 0}>
        <div class="section-head">
          <h2 class="section-title">今日聚焦</h2>
        </div>
        <div class="today-grid">
          <Show when={todos().length > 0}>
            <div class="panel-card" data-testid="today-todos">
              <div class="section-title" style={{ "margin-bottom": "10px" }}>
                未完成待办 ({todos().length})
              </div>
              <ul class="item-list">
                <For each={todos().slice(0, 8)}>
                  {(it) => (
                    <li class="item-row">
                      <button
                        class="todo-check"
                        title="点击勾掉"
                        aria-label={`完成待办：${it.text}`}
                        onClick={() => void handleToggleTodo(it)}
                      />
                      <span class="item-text">{it.text}</span>
                      <button class="item-note-link" onClick={() => props.onOpenNote(it.note_id)}>
                        {it.note_title.slice(0, 12)}
                      </button>
                    </li>
                  )}
                </For>
              </ul>
            </div>
          </Show>

          <Show when={decisions().length > 0}>
            <div class="panel-card" data-testid="today-decisions">
              <div class="section-title" style={{ "margin-bottom": "10px" }}>
                近期决策 ({decisions().length})
              </div>
              <ul class="item-list">
                <For each={decisions().slice(0, 8)}>
                  {(it) => (
                    <li class="item-row">
                      <span class="decision-dot" />
                      <span class="item-text">{it.text}</span>
                      <button class="item-note-link" onClick={() => props.onOpenNote(it.note_id)}>
                        {it.note_title.slice(0, 12)}
                      </button>
                    </li>
                  )}
                </For>
              </ul>
            </div>
          </Show>
        </div>
      </Show>

      <div class="section-head section-head-wrap">
        <h2 class="section-title">最近笔记 ({visibleNotes().length})</h2>
        <div class="stream-filter" role="tablist" aria-label="笔记筛选">
          <button
            role="tab"
            aria-selected={streamFilter() === "all"}
            class={`stream-filter-btn ${streamFilter() === "all" ? "active" : ""}`}
            data-testid="filter-all-notes"
            onClick={() => setStreamFilter("all")}
          >
            全部 ({props.notes.length})
          </button>
          <button
            role="tab"
            aria-selected={streamFilter() === "agent"}
            class={`stream-filter-btn ${streamFilter() === "agent" ? "active" : ""}`}
            data-testid="filter-agent-reports"
            onClick={() => setStreamFilter("agent")}
          >
            Agent 报告 ({agentNotes().length})
          </button>
          <button
            role="tab"
            aria-selected={streamFilter() === "mine"}
            class={`stream-filter-btn ${streamFilter() === "mine" ? "active" : ""}`}
            data-testid="filter-my-notes"
            onClick={() => setStreamFilter("mine")}
          >
            我的随记 ({myNotes().length})
          </button>
        </div>
      </div>

      <Show
        when={visibleNotes().length > 0}
        fallback={
          <div class="empty-state">
            {streamFilter() === "agent"
              ? "还没有自动入库的 Agent 报告。Agent 生成 .md 报告后会自动出现在这里。"
              : streamFilter() === "mine"
                ? "还没有随记。在上方敲下第一条想法，按 ⌘+Enter 即可保存。"
                : "还没有笔记。在上方敲下第一条想法，按 ⌘+Enter 即可保存。"}
          </div>
        }
      >
        <div class="note-stream" data-testid="note-stream">
          <For each={visibleNotes()}>
            {(n) => {
              const badge = formatAgentBadge(n);
              return (
                <button class="note-row" data-testid={`note-row-${n.id}`} onClick={() => props.onOpenNote(n.id)}>
                  <div class="note-row-head">
                    <span class="note-row-title">{n.title}</span>
                    <span class="note-row-meta">
                      <Show when={badge}>
                        <span class="pill pill-green">{badge}</span>
                      </Show>
                      <Show when={n.pending}>
                        <span class="pill pill-amber">待同步</span>
                      </Show>
                      <Show when={n.pinned}>
                        <span class="pill pill-accent">置顶</span>
                      </Show>
                      <span>rev {n.rev}</span>
                      <span>{formatRelativeTime(n.updated_at)}</span>
                    </span>
                  </div>
                  <Show when={n.snippet}>
                    <span class="note-row-snippet">{n.snippet}</span>
                  </Show>
                </button>
              );
            }}
          </For>
        </div>
      </Show>
    </div>
  );
}
