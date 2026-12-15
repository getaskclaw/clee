import { For, Show, createSignal } from "solid-js";
import {
  type Proposal,
  approveProposal,
  rejectProposal,
  undoCommit,
} from "../api";
import { computeLineDiff, formatRelativeTime } from "../markdown";

interface Props {
  proposals: Proposal[];
  onRefresh: () => Promise<void>;
  onOpenNote: (id: string) => void;
  onToast: (msg: string) => void;
}

export function ProposalsView(props: Props) {
  const [filter, setFilter] = createSignal<"pending" | "accepted" | "rejected" | "all">("pending");
  const [busyID, setBusyID] = createSignal<string | null>(null);

  const filtered = () => {
    const f = filter();
    if (f === "all") return props.proposals;
    return props.proposals.filter((p) => p.status === f);
  };

  async function handleApprove(p: Proposal) {
    setBusyID(p.id);
    try {
      const res = await approveProposal(p.id);
      props.onToast(`已批准并写入批次 #${res.seq}`);
      await props.onRefresh();
    } catch (err) {
      props.onToast(`批准失败：${(err as Error).message}`);
    } finally {
      setBusyID(null);
    }
  }

  async function handleReject(p: Proposal) {
    setBusyID(p.id);
    try {
      await rejectProposal(p.id);
      props.onToast("已拒绝该提案");
      await props.onRefresh();
    } catch (err) {
      props.onToast(`操作失败：${(err as Error).message}`);
    } finally {
      setBusyID(null);
    }
  }

  async function handleUndo(p: Proposal) {
    if (!p.commit_seq) return;
    setBusyID(p.id);
    try {
      const res = await undoCommit(p.commit_seq);
      if (res.undone) {
        props.onToast(`已整批撤销（反向提交 #${res.seq}）`);
      } else if (res.proposal_id) {
        props.onToast("检测到后续人工编辑，未覆盖你的内容，已安全生成反向提案待审");
        setFilter("pending");
      }
      await props.onRefresh();
    } catch (err) {
      props.onToast(`撤销失败：${(err as Error).message}`);
    } finally {
      setBusyID(null);
    }
  }

  return (
    <div>
      <div class="filter-bar">
        {(
          [
            ["pending", "待审批"],
            ["accepted", "已批准"],
            ["rejected", "已拒绝"],
            ["all", "全部"],
          ] as const
        ).map(([k, label]) => (
          <button
            class={`nav-tab ${filter() === k ? "active" : ""}`}
            data-testid={`proposal-filter-${k}`}
            onClick={() => setFilter(k)}
          >
            {label}
          </button>
        ))}
      </div>

      <Show
        when={filtered().length > 0}
        fallback={<div class="empty-state">当前分类没有提案。AI 整理或冲突编辑都会先停在这里等你审批。</div>}
      >
        <For each={filtered()}>
          {(p) => (
            <article class="proposal-card" data-testid={`proposal-card-${p.id}`}>
              <div class="proposal-head">
                <div>
                  <div style={{ display: "flex", gap: "6px", "align-items": "center", "flex-wrap": "wrap" }}>
                    <span class="pill pill-accent">{p.origin}</span>
                    <Show when={p.status === "pending"}>
                      <span class="pill pill-amber">待审批</span>
                    </Show>
                    <Show when={p.status === "accepted"}>
                      <span class="pill pill-green">已批准 · seq #{p.commit_seq}</span>
                    </Show>
                    <Show when={p.undone_seq}>
                      <span class="pill">已撤销 · seq #{p.undone_seq}</span>
                    </Show>
                    <Show when={p.status === "rejected"}>
                      <span class="pill pill-red">已拒绝</span>
                    </Show>
                    <span style={{ "font-size": "12px", color: "var(--text-3)" }}>
                      {formatRelativeTime(p.created_at)}
                    </span>
                  </div>
                  <div class="proposal-reason">{p.reason}</div>
                </div>

                <div class="note-actions">
                  <Show when={p.status === "pending"}>
                    <button
                      class="btn btn-sm btn-primary"
                      data-testid={`approve-proposal-${p.id}`}
                      disabled={busyID() === p.id || p.items.some((i) => i.stale)}
                      onClick={() => void handleApprove(p)}
                    >
                      批准生效
                    </button>
                    <button
                      class="btn btn-sm btn-danger"
                      data-testid={`reject-proposal-${p.id}`}
                      disabled={busyID() === p.id}
                      onClick={() => void handleReject(p)}
                    >
                      拒绝
                    </button>
                  </Show>
                  <Show when={p.status === "accepted" && p.commit_seq && !p.undone_seq}>
                    <button
                      class="btn btn-sm btn-amber"
                      data-testid={`undo-proposal-${p.id}`}
                      disabled={busyID() === p.id}
                      onClick={() => void handleUndo(p)}
                    >
                      整批撤销
                    </button>
                  </Show>
                </div>
              </div>

              <For each={p.items}>
                {(item) => {
                  const diff = computeLineDiff(item.before_md, item.after_md);
                  return (
                    <div class="diff-box">
                      <div class="diff-box-head">
                        <span>
                          <button
                            class="item-note-link"
                            style={{ color: "var(--text)", "font-weight": "600", "font-size": "13px" }}
                            onClick={() => props.onOpenNote(item.note_id)}
                          >
                            {item.title}
                          </button>{" "}
                          <span style={{ color: "var(--text-3)" }}>
                            ({item.base_rev === 0 ? "新建" : item.after_md == null ? "删除" : `rev ${item.base_rev} → ${item.base_rev + 1}`})
                          </span>
                        </span>
                        <Show when={item.stale}>
                          <span class="pill pill-red">版本已过期（当前 rev {item.current_rev}）</span>
                        </Show>
                      </div>
                      <div class="diff-lines">
                        <For each={diff}>
                          {(line) => (
                            <div class={`diff-line diff-${line.kind}`}>
                              {line.kind === "add" ? "+ " : line.kind === "del" ? "- " : "  "}
                              {line.text}
                            </div>
                          )}
                        </For>
                      </div>
                    </div>
                  );
                }}
              </For>
            </article>
          )}
        </For>
      </Show>
    </div>
  );
}
