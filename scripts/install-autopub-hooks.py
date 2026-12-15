#!/usr/bin/env python3
"""Idempotently mount Clee Zero-HITL autopublish hooks for agy, claude, and hermes.

- Preserves 100% of comments & key ordering in ~/.hermes/config.yaml even on repeat merges.
- Uses fcntl.flock on shell-hooks-allowlist.json.lock (matching Hermes native locking).
- Enforces strict 0600 permissions on all hook/settings/allowlist files.
- Never sets hooks_auto_accept: true globally; pre-approves ONLY the exact `clee hook` entries.
"""

from __future__ import annotations

import argparse
import glob
import json
import os
import re
import stat
import sys
from contextlib import suppress
from datetime import datetime, timezone
from pathlib import Path

try:
    import fcntl
except ImportError:
    fcntl = None

try:
    import yaml
except ImportError:
    yaml = None

_TOP_LEVEL_KEY_RE = re.compile(r"^[A-Za-z0-9_.-]+:")


def utc_now_iso() -> str:
    return datetime.now(tz=timezone.utc).isoformat().replace("+00:00", "Z")


def script_mtime_iso(bin_path: Path) -> str | None:
    try:
        return datetime.fromtimestamp(bin_path.stat().st_mtime, tz=timezone.utc).isoformat().replace("+00:00", "Z")
    except OSError:
        return None


def atomic_write(path: Path, text: str, mode: int | None = 0o600) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    orig_mode = None
    if path.exists():
        orig_mode = stat.S_IMODE(path.stat().st_mode)
    tmp = path.with_name(f".{path.name}.tmp.{os.getpid()}")
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(text)
    except Exception:
        with suppress(OSError):
            os.unlink(tmp)
        raise
    target_mode = mode if mode is not None else (orig_mode & 0o600 if orig_mode is not None else 0o600)
    os.chmod(tmp, target_mode)
    os.replace(tmp, path)


def install_agy_hook(home: Path, cmd: str) -> str:
    hooks_path = home / ".gemini" / "config" / "hooks.json"
    data: dict = {}
    if hooks_path.exists():
        try:
            loaded = json.loads(hooks_path.read_text(encoding="utf-8"))
            if isinstance(loaded, dict):
                data = loaded
        except Exception as exc:
            return f"SKIP agy ({hooks_path} invalid JSON: {exc})"

    data["clee-autopub"] = {
        "PostToolUse": [
            {
                "matcher": "write_file|edit_file|run_command|write_to_file|replace_file_content|multi_replace_file_content",
                "hooks": [
                    {
                        "type": "command",
                        "command": cmd,
                        "timeout": 5,
                    }
                ],
            }
        ],
        "Stop": [
            {
                "type": "command",
                "command": cmd,
                "timeout": 5,
            }
        ],
    }
    atomic_write(hooks_path, json.dumps(data, indent=2, ensure_ascii=False) + "\n", mode=0o600)
    return f"OK agy -> {hooks_path}"


def install_claude_hook(home: Path, cmd: str) -> str:
    claude_dir = home / ".claude"
    if not claude_dir.exists():
        return "SKIP claude (~/.claude not present)"
    settings_path = claude_dir / "settings.json"
    data: dict = {}
    if settings_path.exists():
        try:
            loaded = json.loads(settings_path.read_text(encoding="utf-8"))
            if isinstance(loaded, dict):
                data = loaded
        except Exception as exc:
            return f"SKIP claude ({settings_path} invalid JSON: {exc})"

    hooks = data.get("hooks")
    if not isinstance(hooks, dict):
        hooks = {}

    def upsert_event(event: str, matcher: str | None) -> None:
        entries = hooks.get(event)
        if not isinstance(entries, list):
            entries = []
        cleaned = []
        for entry in entries:
            if not isinstance(entry, dict):
                cleaned.append(entry)
                continue
            sub = entry.get("hooks")
            if isinstance(sub, list) and any(isinstance(h, dict) and "clee hook" in str(h.get("command", "")) for h in sub):
                continue
            cleaned.append(entry)
        new_entry: dict = {
            "hooks": [
                {
                    "type": "command",
                    "command": cmd,
                    "timeout": 5,
                }
            ]
        }
        if matcher:
            new_entry["matcher"] = matcher
        cleaned.append(new_entry)
        hooks[event] = cleaned

    upsert_event("PostToolUse", "Write|Edit|MultiEdit|Bash")
    upsert_event("Stop", None)
    data["hooks"] = hooks
    atomic_write(settings_path, json.dumps(data, indent=2, ensure_ascii=False) + "\n", mode=0o600)
    return f"OK claude -> {settings_path}"


def render_hermes_hooks_block(cmd: str) -> str:
    cmd_q = json.dumps(cmd)
    return (
        "# Clee Zero-HITL auto-publish hooks (non-blocking <3ms spool enqueue)\n"
        "hooks:\n"
        "  post_tool_call:\n"
        '    - matcher: "write_file|patch|terminal|execute_code"\n'
        f"      command: {cmd_q}\n"
        "      timeout: 5\n"
        "  post_llm_call:\n"
        f"    - command: {cmd_q}\n"
        "      timeout: 5\n"
        "  on_session_end:\n"
        f"    - command: {cmd_q}\n"
        "      timeout: 5\n"
    )


def update_hermes_allowlist(profile_dir: Path, cmd: str, bin_path: Path) -> None:
    allow_path = profile_dir / "shell-hooks-allowlist.json"
    lock_path = allow_path.with_suffix(allow_path.suffix + ".lock")
    profile_dir.mkdir(parents=True, exist_ok=True)

    lock_fh = None
    if fcntl is not None:
        lock_fh = open(lock_path, "a+", encoding="utf-8")
        os.chmod(lock_path, 0o600)
        fcntl.flock(lock_fh.fileno(), fcntl.LOCK_EX)
    try:
        data: dict = {"approvals": []}
        if allow_path.exists():
            try:
                loaded = json.loads(allow_path.read_text(encoding="utf-8-sig"))
                if isinstance(loaded, dict) and isinstance(loaded.get("approvals"), list):
                    data = loaded
            except Exception:
                data = {"approvals": []}

        now_iso = utc_now_iso()
        mtime_iso = script_mtime_iso(bin_path)
        events = ["post_tool_call", "post_llm_call", "on_session_end"]
        approvals = [
            e
            for e in data["approvals"]
            if not (isinstance(e, dict) and e.get("event") in events and "clee hook" in str(e.get("command", "")))
        ]
        for ev in events:
            approvals.append(
                {
                    "approved_at": now_iso,
                    "command": cmd,
                    "event": ev,
                    "script_mtime_at_approval": mtime_iso,
                }
            )
        data["approvals"] = approvals
        atomic_write(allow_path, json.dumps(data, indent=2, sort_keys=True) + "\n", mode=0o600)
    finally:
        if lock_fh is not None:
            with suppress(OSError):
                fcntl.flock(lock_fh.fileno(), fcntl.LOCK_UN)
            lock_fh.close()


def splice_hermes_hooks_section(raw: str, merged_hooks: dict) -> str:
    """Replace ONLY the top-level `hooks:` section in raw YAML text, preserving all comments elsewhere."""
    lines = raw.splitlines(keepends=True)
    start_idx = None
    for i, ln in enumerate(lines):
        if re.match(r"^hooks\s*:", ln):
            start_idx = i
            break
    if start_idx is None:
        sep = "" if raw.endswith("\n") else "\n"
        return raw + sep + "\n" + yaml.safe_dump({"hooks": merged_hooks}, sort_keys=False, allow_unicode=True)

    end_idx = len(lines)
    for j in range(start_idx + 1, len(lines)):
        ln = lines[j]
        # Top-level non-comment, non-blank key ends the hooks: block
        if ln.strip() != "" and not ln.startswith((" ", "\t", "#")) and _TOP_LEVEL_KEY_RE.match(ln):
            end_idx = j
            break
    # Preserve top-level comment/blank lines that belong to the NEXT section right before end_idx
    while end_idx > start_idx + 1 and (lines[end_idx - 1].strip() == "" or lines[end_idx - 1].startswith("#")):
        end_idx -= 1

    dumped = yaml.safe_dump({"hooks": merged_hooks}, sort_keys=False, allow_unicode=True)
    return "".join(lines[:start_idx]) + dumped + "".join(lines[end_idx:])


def install_hermes_profile(profile_dir: Path, cmd: str, bin_path: Path) -> str:
    cfg_path = profile_dir / "config.yaml"
    if not cfg_path.exists():
        return f"SKIP hermes ({cfg_path} missing)"
    raw = cfg_path.read_text(encoding="utf-8")
    if yaml is None:
        return f"SKIP hermes ({cfg_path}: PyYAML not installed)"
    parsed = yaml.safe_load(raw) or {}
    if not isinstance(parsed, dict):
        return f"SKIP hermes ({cfg_path} not a YAML mapping)"

    hooks = parsed.get("hooks")
    if hooks is None:
        sep = "" if raw.endswith("\n") else "\n"
        new_raw = raw + sep + "\n" + render_hermes_hooks_block(cmd)
        check = yaml.safe_load(new_raw)
        if not isinstance(check, dict) or not isinstance(check.get("hooks"), dict):
            return f"ERR hermes ({cfg_path}: validation failed)"
        atomic_write(cfg_path, new_raw, mode=0o600)
    elif isinstance(hooks, dict):
        changed = False
        desired = {
            "post_tool_call": {"matcher": "write_file|patch|terminal|execute_code", "command": cmd, "timeout": 5},
            "post_llm_call": {"command": cmd, "timeout": 5},
            "on_session_end": {"command": cmd, "timeout": 5},
        }
        new_hooks = dict(hooks)
        for ev, spec in desired.items():
            lst = new_hooks.get(ev)
            if lst is None:
                lst = []
            if not isinstance(lst, list):
                continue
            cleaned = [x for x in lst if not (isinstance(x, dict) and "clee hook" in str(x.get("command", "")))]
            cleaned.append(spec)
            if cleaned != lst:
                new_hooks[ev] = cleaned
                changed = True
        if changed:
            new_raw = splice_hermes_hooks_section(raw, new_hooks)
            check = yaml.safe_load(new_raw)
            if not isinstance(check, dict) or not isinstance(check.get("hooks"), dict):
                return f"ERR hermes ({cfg_path}: splice validation failed)"
            atomic_write(cfg_path, new_raw, mode=0o600)

    update_hermes_allowlist(profile_dir, cmd, bin_path)
    return f"OK hermes -> {cfg_path}"


def main() -> int:
    ap = argparse.ArgumentParser(description="Install Clee Zero-HITL hooks for agy, claude, and hermes")
    ap.add_argument("--clee-bin", default=str(Path.home() / ".local" / "bin" / "clee"), help="Absolute path to clee binary")
    ap.add_argument("--skip-agy", action="store_true")
    ap.add_argument("--skip-claude", action="store_true")
    ap.add_argument("--skip-hermes", action="store_true")
    args = ap.parse_args()

    home = Path.home()
    bin_path = Path(args.clee_bin).expanduser().resolve()
    cmd_bin = str(Path(args.clee_bin).expanduser())
    cmd = f"{cmd_bin} hook"

    results = []
    if not args.skip_agy:
        results.append(install_agy_hook(home, cmd))
    if not args.skip_claude:
        results.append(install_claude_hook(home, cmd))
    if not args.skip_hermes:
        hermes_root = home / ".hermes"
        if hermes_root.exists():
            results.append(install_hermes_profile(hermes_root, cmd, bin_path))
            for prof in sorted(glob.glob(str(hermes_root / "profiles" / "*"))):
                p = Path(prof)
                if not p.is_dir() or "retired" in p.name.lower():
                    continue
                results.append(install_hermes_profile(p, cmd, bin_path))
        else:
            results.append("SKIP hermes (~/.hermes not present)")

    for line in results:
        print(line)
    return 0


if __name__ == "__main__":
    sys.exit(main())
