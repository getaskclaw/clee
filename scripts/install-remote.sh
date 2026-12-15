#!/usr/bin/env bash
# Zero-HITL Clee Auto-Publish installer for any Linux host (central cleed host or remote node).
#
# Remote usage (on a remote node, after copying bin/clee + scripts/):
#   CLEE_URL="https://clee.example.com" \
#   CLEE_AGENT_TOKEN="<restricted remote agent token>" \
#   bash scripts/install-remote.sh
#
# Local usage (on the central host where ~/.local/share/clee/agent.sock exists):
#   bash scripts/install-remote.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
CLEE_BIN_DST="$HOME/.local/bin/clee"
CLEE_CFG_DIR="$HOME/.config/clee"
CLEE_AGENT_ENV="$CLEE_CFG_DIR/agent.env"
UNIT_DIR="$HOME/.config/systemd/user"
UNIT_FILE="$UNIT_DIR/clee-watch.service"

mkdir -p "$HOME/.local/bin" "$CLEE_CFG_DIR" "$UNIT_DIR"

# 1. Install or link clee binary
if [[ -n "${CLEE_BIN_SRC:-}" && -x "$CLEE_BIN_SRC" ]]; then
  install -m 0755 "$CLEE_BIN_SRC" "$CLEE_BIN_DST"
elif [[ -x "$REPO_DIR/bin/clee" ]]; then
  if [[ "$REPO_DIR/bin/clee" != "$(readlink -f "$CLEE_BIN_DST" 2>/dev/null || true)" ]]; then
    install -m 0755 "$REPO_DIR/bin/clee" "$CLEE_BIN_DST"
  fi
elif [[ ! -x "$CLEE_BIN_DST" ]]; then
  echo "ERROR: clee binary not found at $REPO_DIR/bin/clee or $CLEE_BIN_DST" >&2
  exit 1
fi

# 2. Resolve and pin canonical CLEE_HOST (Tailscale DNS label > existing agent.env > hostname)
#    so reboot/boot-ordering races before tailscaled starts NEVER split doc-* IDs!
RESOLVED_HOST="${CLEE_HOST:-}"
if [[ -z "$RESOLVED_HOST" ]] && command -v tailscale >/dev/null 2>&1; then
  RESOLVED_HOST="$(python3 -c '
import json, subprocess
try:
    out = subprocess.check_output(["tailscale", "status", "--json"], timeout=3)
    dns = json.loads(out).get("Self", {}).get("DNSName", "").rstrip(".")
    print(dns.split(".")[0] if dns else "")
except Exception:
    print("")
' 2>/dev/null || true)"
fi
if [[ -z "$RESOLVED_HOST" && -f "$CLEE_AGENT_ENV" ]]; then
  RESOLVED_HOST="$(grep -E '^CLEE_HOST=' "$CLEE_AGENT_ENV" | head -n1 | cut -d= -f2- | tr -d "\"'" || true)"
fi
if [[ -z "$RESOLVED_HOST" ]]; then
  RESOLVED_HOST="$(hostname -s 2>/dev/null || hostname)"
fi

# Helper to upsert selected env keys into ~/.config/clee/agent.env atomically with mode 0600
# Reads secret values from process environment (never CLI argv) so tokens never appear in /proc/*/cmdline.
upsert_agent_env() {
  python3 - "$CLEE_AGENT_ENV" "$@" <<'PY'
import os, sys
path = sys.argv[1]
keys = sys.argv[2:]
updates = {k: os.environ[k] for k in keys if k in os.environ and os.environ[k] != ""}

lines = []
seen = set()
if os.path.exists(path):
    with open(path, "r", encoding="utf-8") as f:
        for raw in f:
            s = raw.strip()
            if s and not s.startswith("#") and "=" in s:
                k = s.split("=", 1)[0].strip()
                if k in updates:
                    lines.append(f"{k}={updates[k]}\n")
                    seen.add(k)
                    continue
            lines.append(raw if raw.endswith("\n") else raw + "\n")
for k, v in updates.items():
    if k not in seen:
        lines.append(f"{k}={v}\n")

tmp = f"{path}.tmp.{os.getpid()}"
fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
with os.fdopen(fd, "w", encoding="utf-8") as f:
    f.writelines(lines)
os.chmod(tmp, 0o600)
os.replace(tmp, path)
PY
}

# 3. Configure transport & pinned CLEE_HOST in ~/.config/clee/agent.env (0600)
export CLEE_HOST="$RESOLVED_HOST"
if [[ -S "$HOME/.local/share/clee/agent.sock" && -z "${CLEE_URL:-}" ]]; then
  upsert_agent_env CLEE_HOST
  echo "[clee-install] detected local $HOME/.local/share/clee/agent.sock (pinned CLEE_HOST=${RESOLVED_HOST})"
elif [[ -n "${CLEE_AGENT_TOKEN:-}" ]]; then
  if [[ -z "${CLEE_URL:-}" ]]; then
    echo "ERROR: CLEE_URL is required in remote mode (e.g. CLEE_URL=https://clee.example.com)" >&2
    exit 1
  fi
  export CLEE_URL CLEE_AGENT_TOKEN
  upsert_agent_env CLEE_URL CLEE_AGENT_TOKEN CLEE_HOST
  echo "[clee-install] wrote $CLEE_AGENT_ENV (0600, url=${CLEE_URL}, host=${RESOLVED_HOST})"
elif [[ -f "$CLEE_AGENT_ENV" ]]; then
  upsert_agent_env CLEE_HOST
  echo "[clee-install] kept existing $CLEE_AGENT_ENV (pinned CLEE_HOST=${RESOLVED_HOST})"
else
  upsert_agent_env CLEE_HOST
  echo "[clee-install] WARN: neither local agent.sock nor CLEE_AGENT_TOKEN set; configure CLEE_URL + CLEE_AGENT_TOKEN in $CLEE_AGENT_ENV for remote publish" >&2
fi

# 4. Mount global hooks for agy, claude, and hermes (all 0600, comment-preserving)
python3 "$SCRIPT_DIR/install-autopub-hooks.py" --clee-bin "$CLEE_BIN_DST"

# 5. Install, tighten permissions (0600), enable, and ALWAYS restart systemd --user clee-watch.service
umask 077
cat > "$UNIT_FILE" <<EOF
[Unit]
Description=Clee Zero-HITL pruned inotify + hook spool auto-publish watcher
After=network-online.target tailscaled.service

[Service]
Type=simple
ExecStart=${CLEE_BIN_DST} watch
Restart=always
RestartSec=3

[Install]
WantedBy=default.target
EOF
chmod 0600 "$UNIT_FILE"

export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
systemctl --user daemon-reload
systemctl --user enable clee-watch.service
systemctl --user restart clee-watch.service
systemctl --user is-active clee-watch.service

# 6. Check loginctl linger so headless VPS user services survive SSH logout
if command -v loginctl >/dev/null 2>&1; then
  LINGER_STATE="$(loginctl show-user "$USER" -p Linger --value 2>/dev/null || true)"
  if [[ "$LINGER_STATE" != "yes" ]]; then
    if loginctl enable-linger "$USER" 2>/dev/null; then
      echo "[clee-install] enabled systemd user linger for $USER"
    else
      echo "[clee-install] WARN: loginctl Linger=${LINGER_STATE:-unknown}; run 'sudo loginctl enable-linger $USER' so clee-watch survives SSH logout" >&2
    fi
  else
    echo "[clee-install] systemd user linger already enabled (Linger=yes)"
  fi
fi

echo "[clee-install] DONE: hooks mounted + clee-watch.service restarted and active"
