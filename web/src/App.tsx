import { Show, createSignal, onCleanup, onMount } from "solid-js";
import { stripBase, withBase } from "./base";
import {
  type FlushResult,
  type HealthInfo,
  type ItemRow,
  type NoteSummary,
  type Proposal,
  deriveLocalTitle,
  fetchHealth,
  fetchItems,
  fetchNotes,
  fetchProposals,
  flushOfflineQueue,
  loginToken,
  syncLocalCache,
} from "./api";
import { getAllCachedNotes, listPendingOps } from "./localdb";
import { CaptureTodayView } from "./components/CaptureTodayView";
import { NoteView } from "./components/NoteView";
import { ProposalsView } from "./components/ProposalsView";
import { SearchModal } from "./components/SearchModal";

type Route =
  | { page: "home" }
  | { page: "note"; id: string }
  | { page: "proposals" };

function parseRoute(pathname: string): Route {
  if (pathname === "/proposals") return { page: "proposals" };
  if (pathname.startsWith("/n/")) {
    const id = decodeURIComponent(pathname.slice(3));
    if (id) return { page: "note", id };
  }
  return { page: "home" };
}

export function App() {
  const [route, setRoute] = createSignal<Route>(parseRoute(stripBase(window.location.pathname)));
  const [notes, setNotes] = createSignal<NoteSummary[]>([]);
  const [humanNotes, setHumanNotes] = createSignal<NoteSummary[]>([]);
  const [agentNotes, setAgentNotes] = createSignal<NoteSummary[]>([]);
  const [items, setItems] = createSignal<ItemRow[]>([]);
  const [proposals, setProposals] = createSignal<Proposal[]>([]);
  const [health, setHealth] = createSignal<HealthInfo | null>(null);
  const [searchOpen, setSearchOpen] = createSignal(false);
  const [searchInit, setSearchInit] = createSignal("");
  const [toast, setToast] = createSignal("");
  const [pendingCount, setPendingCount] = createSignal(0);
  const [needAuth, setNeedAuth] = createSignal(false);
  const [tokenInput, setTokenInput] = createSignal("");
  const [theme, setTheme] = createSignal<"dark" | "light">(
    (localStorage.getItem("clee_theme") as "dark" | "light") || "dark"
  );

  let toastTimer: number | undefined;
  function showToast(msg: string) {
    setToast(msg);
    window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(() => setToast(""), 2800);
  }

  function applyTheme(t: "dark" | "light") {
    setTheme(t);
    document.documentElement.dataset.theme = t;
    localStorage.setItem("clee_theme", t);
  }

  function navigate(path: string) {
    const full = withBase(path);
    if (window.location.pathname !== full) {
      window.history.pushState({}, "", full);
    }
    setRoute(parseRoute(path));
    window.scrollTo({ top: 0 });
  }

  const pendingProposalsCount = () => proposals().filter((p) => p.status === "pending").length;

  async function refreshAll(): Promise<{ remaining: number }> {
    let flushRes: FlushResult = { flushed: 0, remaining: 0, failed: 0 };
    try {
      const h = await fetchHealth();
      setHealth(h);
      flushRes = await flushOfflineQueue();
      if (flushRes.unauthorized) {
        const pendingOps = await listPendingOps();
        setPendingCount(pendingOps.length);
        setNeedAuth(true);
        return { remaining: pendingOps.length };
      }
      const [humanServer, docServer, its, props, pendingOps] = await Promise.all([
        fetchNotes(60, "human"),
        fetchNotes(60, "doc"),
        fetchItems("", 50),
        fetchProposals("all"),
        listPendingOps(),
      ]);
      setPendingCount(pendingOps.length);
      // Merge unsynced offline notes cleanly into their matching stream (human vs doc-*)
      // so high-volume agent reports NEVER crowd personal notes out of "我的随记".
      const pendingByNoteID = new Map(pendingOps.map((op) => [op.note_id, op]));
      const mergeStream = (serverList: NoteSummary[], isDocStream: boolean): NoteSummary[] => {
        const serverIDs = new Set(serverList.map((n) => n.id));
        const merged = serverList.map((n) => {
          const op = pendingByNoteID.get(n.id);
          return op ? { ...n, pending: true, syncError: op.last_error } : n;
        });
        const pendingOnly: NoteSummary[] = pendingOps
          .filter((op) => !serverIDs.has(op.note_id) && op.note_id.startsWith("doc-") === isDocStream)
          .map((op) => ({
            id: op.note_id,
            rev: 0,
            seq: 0,
            title: deriveLocalTitle(op.md),
            snippet: op.md.replace(/\s+/g, " ").slice(0, 120),
            origin: op.origin,
            pinned: false,
            updated_at: op.created_at,
            pending: true,
            syncError: op.last_error,
          }));
        return [...pendingOnly, ...merged];
      };
      const mergedHuman = mergeStream(humanServer, false);
      const mergedDocs = mergeStream(docServer, true);
      const combined = [...mergedHuman, ...mergedDocs].sort((a, b) => {
        if (Boolean(a.pending) !== Boolean(b.pending)) return a.pending ? -1 : 1;
        if (a.pinned !== b.pinned) return a.pinned ? -1 : 1;
        if (a.seq !== b.seq) return b.seq - a.seq;
        return b.updated_at - a.updated_at;
      });
      setHumanNotes(mergedHuman);
      setAgentNotes(mergedDocs);
      setNotes(combined);
      setItems(its);
      setProposals(props);
      setNeedAuth(false);
      void syncLocalCache().catch(() => {});
      return { remaining: pendingOps.length };
    } catch (err) {
      const status = (err as { status?: number }).status;
      if (status === 401) {
        const pendingOps = await listPendingOps();
        setPendingCount(pendingOps.length);
        setNeedAuth(true);
        return { remaining: pendingOps.length };
      }
      // Offline fallback: render cached local IndexedDB notes cleanly + live pending count
      const [cached, pendingOps] = await Promise.all([getAllCachedNotes(), listPendingOps()]);
      setPendingCount(pendingOps.length);
      if (cached.length > 0) {
        const mapped: NoteSummary[] = cached.map((c) => ({
          id: c.id,
          rev: c.rev,
          seq: c.seq,
          title: c.title,
          snippet: c.md.replace(/\s+/g, " ").slice(0, 120),
          origin: c.origin,
          pinned: c.pinned,
          updated_at: c.updated_at,
          pending: c.pending,
        }));
        setNotes(mapped);
        setHumanNotes(mapped.filter((n) => !n.id.startsWith("doc-")));
        setAgentNotes(mapped.filter((n) => n.id.startsWith("doc-")));
      }
      return { remaining: pendingOps.length };
    }
  }

  onMount(() => {
    applyTheme(theme());
    void refreshAll();

    const onPop = () => setRoute(parseRoute(stripBase(window.location.pathname)));
    const onMessage = (e: MessageEvent) => {
      if (e.origin !== window.location.origin || !e.data || typeof e.data !== "object") return;
      const msg = e.data as { type?: string; path?: string; theme?: string };
      if (msg.type === "clee:navigate" && typeof msg.path === "string" && msg.path.startsWith("/")) {
        navigate(msg.path);
        void refreshAll();
      } else if (msg.type === "clee:theme" && (msg.theme === "dark" || msg.theme === "light")) {
        applyTheme(msg.theme);
      } else if (msg.type === "clee:refresh") {
        void refreshAll();
      }
    };
    const onOnline = () => {
      void refreshAll().then(({ remaining }) => {
        if (remaining === 0) {
          showToast("网络已恢复，已同步最新笔记");
        } else {
          showToast(`仍有 ${remaining} 条待同步，点击顶部可重试`);
        }
      });
    };
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setSearchInit("");
        setSearchOpen((v) => !v);
        return;
      }
      if (e.key === "Escape" && !e.defaultPrevented && !e.isComposing && e.keyCode !== 229) {
        if (searchOpen()) {
          e.preventDefault();
          setSearchOpen(false);
          return;
        }
        if (window.parent && window.parent !== window) {
          e.preventDefault();
          window.parent.postMessage({ type: "clee:escape" }, window.location.origin);
        }
      }
    };
    window.addEventListener("popstate", onPop);
    window.addEventListener("online", onOnline);
    window.addEventListener("keydown", onKey);
    window.addEventListener("message", onMessage);
    onCleanup(() => {
      window.removeEventListener("popstate", onPop);
      window.removeEventListener("online", onOnline);
      window.removeEventListener("keydown", onKey);
      window.removeEventListener("message", onMessage);
    });
  });

  async function handleLogin(e: SubmitEvent) {
    e.preventDefault();
    try {
      await loginToken(tokenInput().trim());
      setTokenInput("");
      setNeedAuth(false);
      await refreshAll();
    } catch {
      showToast("口令错误");
    }
  }

  return (
    <div class="app-shell">
      <header class="topbar">
        <div class="topbar-left">
          <button class="brand" onClick={() => navigate("/")}>
            <span class="brand-dot" />
            <span>Clee</span>
          </button>
          <nav class="nav-tabs" aria-label="主导航">
            <button
              class={`nav-tab ${route().page === "home" ? "active" : ""}`}
              data-testid="nav-home"
              onClick={() => navigate("/")}
            >
              随手记
            </button>
            <button
              class={`nav-tab ${route().page === "proposals" ? "active" : ""}`}
              data-testid="nav-proposals"
              onClick={() => navigate("/proposals")}
            >
              <span>提案箱</span>
              <Show when={pendingProposalsCount() > 0}>
                <span class="badge" data-testid="proposals-badge">
                  {pendingProposalsCount()}
                </span>
              </Show>
            </button>
          </nav>
        </div>

        <div class="topbar-right">
          <Show when={pendingCount() > 0}>
            <button
              class="btn btn-sm btn-amber"
              data-testid="pending-sync-pill"
              onClick={() =>
                void refreshAll().then(({ remaining }) =>
                  showToast(remaining === 0 ? "离线队列已全部同步" : `仍有 ${remaining} 条待同步`)
                )
              }
            >
              待同步 {pendingCount()}
            </button>
          </Show>
          <button
            class="search-trigger"
            data-testid="open-search-btn"
            onClick={() => {
              setSearchInit("");
              setSearchOpen(true);
            }}
          >
            <span>搜索</span>
            <span class="kbd">⌘K</span>
          </button>
          <button
            class="icon-btn"
            data-testid="theme-toggle"
            title="切换深浅色"
            onClick={() => applyTheme(theme() === "dark" ? "light" : "dark")}
          >
            {theme() === "dark" ? "浅色" : "深色"}
          </button>
        </div>
      </header>

      <main class="main-wrap">
        <Show when={needAuth()}>
          <form class="panel-card" style={{ "max-width": "380px", margin: "48px auto" }} onSubmit={(e) => void handleLogin(e)}>
            <h2 style={{ margin: "0 0 12px", "font-size": "16px" }}>输入访问口令</h2>
            <input
              type="password"
              class="capture-input"
              style={{ "min-height": "40px", border: "1px solid var(--border-strong)", "border-radius": "8px", padding: "8px 10px" }}
              value={tokenInput()}
              onInput={(e) => setTokenInput(e.currentTarget.value)}
              placeholder="CLEE_TOKEN"
            />
            <div style={{ "margin-top": "12px", display: "flex", "justify-content": "flex-end" }}>
              <button class="btn btn-primary" type="submit">
                解锁
              </button>
            </div>
          </form>
        </Show>

        <Show when={!needAuth()}>
          <Show when={route().page === "home"}>
            <CaptureTodayView
              notes={notes()}
              humanNotes={humanNotes()}
              agentNotes={agentNotes()}
              items={items()}
              onOpenNote={(id) => navigate(`/n/${encodeURIComponent(id)}`)}
              onRefresh={async () => { await refreshAll(); }}
              onToast={showToast}
            />
          </Show>

          <Show when={route().page === "note"}>
            <NoteView
              noteID={(route() as { page: "note"; id: string }).id}
              exporterAvailable={Boolean(health()?.exporter_available)}
              onBack={() => navigate("/")}
              onOpenNote={(id) => navigate(`/n/${encodeURIComponent(id)}`)}
              onOpenProposals={() => navigate("/proposals")}
              onSearchWiki={(target) => {
                setSearchInit(target);
                setSearchOpen(true);
              }}
              onRefreshGlobal={async () => { await refreshAll(); }}
              onToast={showToast}
            />
          </Show>

          <Show when={route().page === "proposals"}>
            <ProposalsView
              proposals={proposals()}
              onRefresh={async () => { await refreshAll(); }}
              onOpenNote={(id) => navigate(`/n/${encodeURIComponent(id)}`)}
              onToast={showToast}
            />
          </Show>
        </Show>
      </main>

      <Show when={searchOpen()}>
        <SearchModal
          initialQuery={searchInit()}
          onClose={() => setSearchOpen(false)}
          onSelect={(id) => {
            setSearchOpen(false);
            navigate(`/n/${encodeURIComponent(id)}`);
          }}
        />
      </Show>

      <Show when={toast()}>
        <div class="toast" role="status" data-testid="toast">
          {toast()}
        </div>
      </Show>
    </div>
  );
}
