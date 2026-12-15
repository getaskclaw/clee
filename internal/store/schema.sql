-- Authoritative 4-table strict schema (verified in red-team review)
-- plus rebuildable derived indexes (contentless CJK-spaced FTS5, #todo/#decision items, [[links]], assets, mirror cursor).

CREATE TABLE IF NOT EXISTS proposals (
  id TEXT PRIMARY KEY,
  origin TEXT NOT NULL,
  reason TEXT NOT NULL,
  items_json TEXT NOT NULL CHECK(json_valid(items_json) AND json_type(items_json)='array' AND json_array_length(items_json)>0),
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  rejected_at INTEGER
) STRICT;

CREATE TABLE IF NOT EXISTS commits (
  seq INTEGER PRIMARY KEY,
  op_id TEXT NOT NULL UNIQUE,
  request_hash TEXT NOT NULL,
  approved_by TEXT NOT NULL CHECK(approved_by='human'),
  proposal_id TEXT UNIQUE REFERENCES proposals(id),
  undo_of INTEGER UNIQUE REFERENCES commits(seq),
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  CHECK(proposal_id IS NULL OR undo_of IS NULL)
) STRICT;

CREATE TABLE IF NOT EXISTS revisions (
  note_id TEXT NOT NULL,
  rev INTEGER NOT NULL CHECK(rev>0),
  seq INTEGER NOT NULL REFERENCES commits(seq),
  md TEXT,
  origin TEXT NOT NULL,
  PRIMARY KEY(note_id, rev),
  UNIQUE(seq, note_id)
) STRICT;

CREATE TABLE IF NOT EXISTS notes (
  id TEXT PRIMARY KEY,
  head INTEGER NOT NULL,
  FOREIGN KEY(id, head) REFERENCES revisions(note_id, rev)
) STRICT;

CREATE VIEW IF NOT EXISTS live AS
  SELECT n.id, n.head AS rev, r.seq, r.md, r.origin, c.created_at AS updated_at
  FROM notes n
  JOIN revisions r ON r.note_id = n.id AND r.rev = n.head
  JOIN commits c ON c.seq = r.seq
  WHERE r.md IS NOT NULL;

CREATE TRIGGER IF NOT EXISTS check_base BEFORE INSERT ON revisions
WHEN NEW.rev <> coalesce((SELECT head FROM notes WHERE id = NEW.note_id), 0) + 1
BEGIN
  SELECT raise(ABORT, 'stale revision');
END;

CREATE TRIGGER IF NOT EXISTS advance_head AFTER INSERT ON revisions
BEGIN
  INSERT INTO notes(id, head) VALUES(NEW.note_id, NEW.rev)
  ON CONFLICT(id) DO UPDATE SET head = excluded.head;
END;

CREATE TRIGGER IF NOT EXISTS proposal_locked BEFORE UPDATE ON proposals
WHEN OLD.rejected_at IS NOT NULL
  OR NEW.rejected_at IS NULL
  OR NEW.id <> OLD.id
  OR NEW.origin <> OLD.origin
  OR NEW.reason <> OLD.reason
  OR NEW.items_json <> OLD.items_json
  OR NEW.created_at <> OLD.created_at
  OR EXISTS(SELECT 1 FROM commits WHERE proposal_id = OLD.id)
BEGIN
  SELECT raise(ABORT, 'proposal locked');
END;

CREATE TRIGGER IF NOT EXISTS reject_closed BEFORE INSERT ON commits
WHEN NEW.proposal_id IS NOT NULL
  AND EXISTS(SELECT 1 FROM proposals WHERE id = NEW.proposal_id AND rejected_at IS NOT NULL)
BEGIN
  SELECT raise(ABORT, 'rejected proposal');
END;

-- Derived, completely rebuildable index tables (always updated inside the same BEGIN IMMEDIATE transaction)

CREATE TABLE IF NOT EXISTS fts_map (
  rowid INTEGER PRIMARY KEY,
  note_id TEXT NOT NULL UNIQUE,
  title TEXT NOT NULL,
  pinned INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
) STRICT;

CREATE VIRTUAL TABLE IF NOT EXISTS notes_fts USING fts5(
  title,
  body,
  content='',
  contentless_delete=1,
  tokenize='unicode61'
);

CREATE TABLE IF NOT EXISTS note_items (
  note_id TEXT NOT NULL,
  line_no INTEGER NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('todo', 'done', 'decision')),
  text TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY(note_id, line_no)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_note_items_kind ON note_items(kind, updated_at DESC);

CREATE TABLE IF NOT EXISTS note_links (
  from_id TEXT NOT NULL,
  to_target TEXT NOT NULL,
  PRIMARY KEY(from_id, to_target)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_note_links_target ON note_links(to_target);

CREATE TABLE IF NOT EXISTS assets (
  id TEXT PRIMARY KEY,
  sha256 TEXT NOT NULL,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL,
  ext TEXT NOT NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;

CREATE TABLE IF NOT EXISTS mirror_state (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
) STRICT;
