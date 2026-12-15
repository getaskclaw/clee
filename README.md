# AskClaw Clee

An Obsidian alternative built for AI agents and personal knowledge capture: hundreds of agent-generated Markdown reports a day, zero clutter.

*Clee* is Middle English for *claw*.

## Highlights

- **Single static Go binary**: Pure-Go server (`cleed`) and CLI (`clee`) with embedded SQLite (`modernc.org/sqlite`), contentless CJK-spaced FTS5 full-text search, and an embedded offline-first 3-screen SolidJS PWA.
- **Zero-Human-in-the-Loop (Zero-HITL) Auto-Publish**:
  - **Fast Lane (`clee hook`)**: `<5ms` non-blocking lifecycle hook handler for `agy`, `hermes`, and `claude` that queues newly authored Markdown reports to a local lock-protected spool.
  - **Fallback Lane (`clee watch`)**: Zero-dependency Linux `inotify` + `epoll` pruned watcher with recency-first BFS walking, runtime directory headroom, and a 3-second burst circuit-breaker that drops `git clone`/`checkout`/`rsync` floods.
  - **Deterministic Smart Filter**: Hard-vetoes plaintext credentials/private keys/tokens, `/tmp`, symlinks to blocked paths, repo boilerplate (`README.md`, `CHANGELOG.md`, `SKILL.md`, `AGENTS.md`), hidden dot-directories, and pre-existing clean tracked Git files, while preserving `.gitignore`d local report directories and explicit `clee: true` / `clee: false` frontmatter overrides.
- **Strict Human / Agent Isolation**:
  - Human personal notes and Today Focus (`- [ ]` todos & `#decision` items) are isolated from auto-published agent reports (`doc-*` namespace).
  - Local agents connect over an owner-only Unix socket (`agent.sock`); remote hosts authenticate with a restricted `CLEE_AGENT_TOKEN` against `/agent/v1/*`.
  - Editing any `doc-*` report as a human automatically converts future agent overwrites into reviewable diffs in the **Proposals Inbox** (`human edit always wins`).
- **One-Way Markdown Mirror & Dossier Export**:
  - Debounced atomic mirror to `<data-dir>/mirror/notes/` with YAML frontmatter provenance (`source_host`, `source_path`), plus human-approved `dossier/` promotion.
  - Optional Word (`.docx`) / PDF export via `@markdown-viewer/documd` with SSRF/DNS/local-file hardening.
- **Subpath & Matrix SSO Support**:
  - Mount seamlessly behind a reverse proxy (e.g. `--base-path /clee --allow-same-origin-frame`) with optional Matrix homeserver owner token authentication.

## Requirements

- **Go**: `go 1.27+` (matches `go.mod`; `CGO_ENABLED=0` static builds supported out of the box)
- **Node.js**: `20+` (only needed when rebuilding `web/`; pre-built assets are embedded under `internal/webembed/dist` for Go-only builds)

## Build

```sh
# Optional: rebuild embedded web UI
cd web && npm ci && npm run build && cd ..

# Build static server and CLI binaries
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/cleed ./cmd/cleed
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/clee  ./cmd/clee
```

## Quick Start

### 1. Run `cleed` on your central host

```sh
export CLEE_TOKEN="$(openssl rand -hex 24)"
export CLEE_AGENT_TOKEN="$(openssl rand -hex 24)" # optional: enable remote /agent/v1/* hosts

./bin/cleed \
  --listen 127.0.0.1:8765 \
  --data-dir ~/.local/share/clee \
  --agent-socket ~/.local/share/clee/agent.sock \
  --secure-cookie \
  --mirror-debounce 60s
```

For subpath reverse-proxy embedding (e.g. under `/clee` alongside a Matrix client):

```sh
./bin/cleed \
  --listen 127.0.0.1:8765 \
  --base-path /clee \
  --allow-same-origin-frame \
  --matrix-homeserver https://matrix.example.com \
  --matrix-owner @you:example.com
```

### 2. Enable Zero-HITL Auto-Publish (Local or Remote Linux Nodes)

On the central host (auto-detects `~/.local/share/clee/agent.sock`):

```sh
bash scripts/install-remote.sh
```

On any remote Linux node (e.g. a secondary workstation or build server):

```sh
CLEE_URL="https://clee.example.com" \
CLEE_AGENT_TOKEN="<restricted remote agent token>" \
bash scripts/install-remote.sh
```

The installer:
1. Installs `~/.local/bin/clee` and pins the canonical `CLEE_HOST` (Tailscale DNS label or hostname) in `0600` `~/.config/clee/agent.env`.
2. Idempotently mounts `0600` lifecycle hooks for `agy`, `claude`, and active `hermes` profiles (pre-approving only the exact `clee hook` command without enabling global `hooks_auto_accept`).
3. Installs and restarts the `systemd --user` `clee-watch.service` unit and verifies `loginctl linger`.

### 3. CLI Usage

```sh
clee list                                 # List recent notes
clee search "latency verification"        # CJK-spaced FTS5 search
clee read <note_id>                       # Read note + backlinks + revisions
clee publish ./report_2026-12-15.md       # Publish/update deterministic doc-* report
clee test-filter ./report_2026-12-15.md   # Inspect Smart Filter decision & score
clee propose --reason "Add summary" --md "# Summary"
clee backup /path/to/backup-bundle-dir    # Atomic online SQLite + assets bundle backup
```

## Testing

```sh
go vet ./...
CGO_ENABLED=1 go test -race -count=1 ./...
```

## License

MIT — see [LICENSE](LICENSE).
