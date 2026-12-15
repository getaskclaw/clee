package store

import (
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/getaskclaw/clee/internal/cjk"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

var (
	ErrNotFound         = errors.New("not found")
	ErrStaleRevision    = errors.New("stale revision")
	ErrOpIDConflict     = errors.New("op_id already used with different payload")
	ErrProposalClosed   = errors.New("proposal already accepted or rejected")
	ErrInvalidInput     = errors.New("invalid input")
	ErrAlreadyUndone    = errors.New("commit already undone")
	reSafeID            = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	reSafeExt           = regexp.MustCompile(`^[a-z0-9]{1,8}$`)
)

type Store struct {
	db         *sql.DB
	dbPath     string
	assetsDir  string
	mu         sync.Mutex
	onChangeFn func(seq int64)
}

type Note struct {
	ID        string `json:"id"`
	Rev       int    `json:"rev"`
	Seq       int64  `json:"seq"`
	Title     string `json:"title"`
	MD        string `json:"md"`
	Origin    string `json:"origin"`
	Pinned    bool   `json:"pinned"`
	UpdatedAt int64  `json:"updated_at"`
}

type NoteSummary struct {
	ID        string `json:"id"`
	Rev       int    `json:"rev"`
	Seq       int64  `json:"seq"`
	Title     string `json:"title"`
	Snippet   string `json:"snippet"`
	Origin    string `json:"origin"`
	Pinned    bool   `json:"pinned"`
	UpdatedAt int64  `json:"updated_at"`
}

type Revision struct {
	NoteID    string  `json:"note_id"`
	Rev       int     `json:"rev"`
	Seq       int64   `json:"seq"`
	MD        *string `json:"md"`
	Origin    string  `json:"origin"`
	CreatedAt int64   `json:"created_at"`
}

type SearchHit struct {
	ID        string  `json:"id"`
	Rev       int     `json:"rev"`
	Title     string  `json:"title"`
	Snippet   string  `json:"snippet"`
	Origin    string  `json:"origin"`
	UpdatedAt int64   `json:"updated_at"`
	Score     float64 `json:"score"`
}

type ItemRow struct {
	NoteID    string `json:"note_id"`
	NoteTitle string `json:"note_title"`
	LineNo    int    `json:"line_no"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	UpdatedAt int64  `json:"updated_at"`
}

type Backlink struct {
	FromID    string `json:"from_id"`
	FromTitle string `json:"from_title"`
	UpdatedAt int64  `json:"updated_at"`
}

type ChangeRecord struct {
	ID        string `json:"id"`
	Rev       int    `json:"rev"`
	Seq       int64  `json:"seq"`
	Title     string `json:"title,omitempty"`
	MD        string `json:"md,omitempty"`
	Origin    string `json:"origin"`
	Deleted   bool   `json:"deleted"`
	Pinned    bool   `json:"pinned"`
	UpdatedAt int64  `json:"updated_at"`
}

type ChangesResponse struct {
	Changes     []ChangeRecord `json:"changes"`
	LatestSeq   int64          `json:"latest_seq"`
	NextSeq     int64          `json:"next_seq"`
	NextAfterID string         `json:"next_after_id"`
	HasMore     bool           `json:"has_more"`
	PinnedIDs   []string       `json:"pinned_ids"`
}

type MirrorCursor struct {
	Seq     int64  `json:"seq"`
	AfterID string `json:"after_id"`
}

type ProposalItem struct {
	NoteID  string  `json:"note_id"`
	BaseRev int     `json:"base_rev"`
	AfterMD *string `json:"after_md"` // nil means delete
}

type ProposalItemDiff struct {
	NoteID     string  `json:"note_id"`
	Title      string  `json:"title"`
	BaseRev    int     `json:"base_rev"`
	CurrentRev int     `json:"current_rev"`
	Stale      bool    `json:"stale"`
	BeforeMD   *string `json:"before_md"`
	AfterMD    *string `json:"after_md"`
}

type Proposal struct {
	ID         string             `json:"id"`
	Origin     string             `json:"origin"`
	Reason     string             `json:"reason"`
	Status     string             `json:"status"` // pending, accepted, rejected
	CommitSeq  *int64             `json:"commit_seq,omitempty"`
	UndoneSeq  *int64             `json:"undone_seq,omitempty"`
	CreatedAt  int64              `json:"created_at"`
	RejectedAt *int64             `json:"rejected_at,omitempty"`
	Items      []ProposalItemDiff `json:"items"`
}

type SaveRequest struct {
	NoteID             string `json:"note_id"`
	OpID               string `json:"op_id"`
	BaseRev            int    `json:"base_rev"`
	MD                 string `json:"md"`
	Origin             string `json:"origin"`
	Append             bool   `json:"append"`
	ConflictToProposal bool   `json:"conflict_to_proposal"`
}

type SaveResult struct {
	Note       *Note  `json:"note,omitempty"`
	Seq        int64  `json:"seq,omitempty"`
	Idempotent bool   `json:"idempotent,omitempty"`
	Conflict   bool   `json:"conflict,omitempty"`
	ProposalID string `json:"proposal_id,omitempty"`
	CurrentRev int    `json:"current_rev,omitempty"`
	CurrentMD  string `json:"current_md,omitempty"`
}

type UndoResult struct {
	Undone       bool     `json:"undone"`
	Seq          int64    `json:"seq,omitempty"`
	Idempotent   bool     `json:"idempotent,omitempty"`
	ProposalID   string   `json:"proposal_id,omitempty"`
	DriftedNotes []string `json:"drifted_notes,omitempty"`
}

type Asset struct {
	ID        string `json:"id"`
	SHA256    string `json:"sha256"`
	MIME      string `json:"mime"`
	Size      int64  `json:"size"`
	Ext       string `json:"ext"`
	CreatedAt int64  `json:"created_at"`
}

// Open opens (or creates) the SQLite database with strict WAL/FK/synchronous pragmas.
func Open(dbPath, assetsDir string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("mkdir db dir: %w", err)
		}
	}
	if assetsDir != "" {
		if err := os.MkdirAll(assetsDir, 0o700); err != nil {
			return nil, fmt.Errorf("mkdir assets dir: %w", err)
		}
	}

	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)&_pragma=journal_mode(WAL)", dbPath)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single-writer connection guarantees zero SQLITE_BUSY write contention
	// while keeping WAL pragmas sticky on the single connection.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA synchronous = FULL",
		"PRAGMA busy_timeout = 5000",
	}
	if dbPath != ":memory:" {
		pragmas = append([]string{"PRAGMA journal_mode = WAL"}, pragmas...)
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}

	return &Store{
		db:        db,
		dbPath:    dbPath,
		assetsDir: assetsDir,
	}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// SetOnChange registers an optional callback invoked after a commit succeeds.
func (s *Store) SetOnChange(fn func(seq int64)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onChangeFn = fn
}

func (s *Store) notifyChange(seq int64) {
	if s.onChangeFn != nil && seq > 0 {
		go s.onChangeFn(seq)
	}
}

func (s *Store) SQLiteVersion() (string, error) {
	var ver string
	err := s.db.QueryRow("SELECT sqlite_version()").Scan(&ver)
	return ver, err
}

func (s *Store) IntegrityCheck() (string, error) {
	var res string
	err := s.db.QueryRow("PRAGMA integrity_check").Scan(&res)
	return res, err
}

func hashRequest(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func beginImmediate(db *sql.DB) (*sql.Tx, error) {
	// The connection DSN sets _txlock=immediate, so db.Begin() acquires a SQLite
	// RESERVED write lock up front (BEGIN IMMEDIATE), avoiding mid-tx lock upgrades.
	return db.Begin()
}

// SanitizeOrigin strips control characters / newlines from provenance tags so they
// cannot inject arbitrary lines into YAML frontmatter or logs.
func SanitizeOrigin(origin string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(origin) {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	runes := []rune(out)
	if len(runes) > 80 {
		out = string(runes[:80])
	}
	return out
}

// NoteHistoryInfo summarizes whether a note ID has ever existed, whether its head
// is currently soft-deleted (tombstone), and whether any revision in its history
// was authored by a human (non-`agent:` origin).
type NoteHistoryInfo struct {
	Exists           bool
	Head             int
	Deleted          bool
	HasHumanEdit     bool
	LastTombstoneRev int
}

// GetNoteHistoryInfo inspects the full revision history of a note ID (including tombstones).
func (s *Store) GetNoteHistoryInfo(id string) (NoteHistoryInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var info NoteHistoryInfo
	var isNull int
	err := s.db.QueryRow(`
		SELECT n.head, CASE WHEN r.md IS NULL THEN 1 ELSE 0 END
		FROM notes n
		JOIN revisions r ON r.note_id = n.id AND r.rev = n.head
		WHERE n.id = ?`, id).Scan(&info.Head, &isNull)
	if errors.Is(err, sql.ErrNoRows) {
		return info, nil
	}
	if err != nil {
		return info, err
	}
	info.Exists = true
	info.Deleted = isNull == 1

	var hasHuman int
	if err := s.db.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM revisions
			WHERE note_id = ? AND (origin = '' OR origin NOT LIKE 'agent:%')
		)`, id).Scan(&hasHuman); err != nil {
		return info, err
	}
	info.HasHumanEdit = hasHuman == 1

	if err := s.db.QueryRow(`
		SELECT COALESCE(MAX(rev), 0) FROM revisions WHERE note_id = ? AND md IS NULL`, id,
	).Scan(&info.LastTombstoneRev); err != nil {
		return info, err
	}
	return info, nil
}

// SaveNote creates, appends to, or updates a note atomically with op_id idempotency.
// When Append=true (e.g. mobile capture), it never returns a 412/stale conflict.
// When BaseRev != head and ConflictToProposal=true, it routes the conflicting edit
// into the Proposals Inbox instead of discarding edits or showing a merge modal.
func (s *Store) SaveNote(req SaveRequest) (SaveResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if req.NoteID == "" {
		req.NoteID = NewULID()
	}
	if !reSafeID.MatchString(req.NoteID) {
		return SaveResult{}, fmt.Errorf("%w: invalid note_id", ErrInvalidInput)
	}
	if req.OpID == "" {
		req.OpID = NewULID()
	}
	req.Origin = SanitizeOrigin(req.Origin)
	if req.Origin == "" {
		req.Origin = "human"
	}

	reqHash := hashRequest(map[string]any{
		"action":  "save",
		"note_id": req.NoteID,
		"base":    req.BaseRev,
		"append":  req.Append,
		"md":      req.MD,
		"origin":  req.Origin,
	})

	tx, err := beginImmediate(s.db)
	if err != nil {
		return SaveResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. op_id idempotency check
	var existingSeq int64
	var existingHash string
	err = tx.QueryRow("SELECT seq, request_hash FROM commits WHERE op_id = ?", req.OpID).Scan(&existingSeq, &existingHash)
	if err == nil {
		if existingHash != reqHash {
			return SaveResult{}, ErrOpIDConflict
		}
		note, err := getNoteTx(tx, req.NoteID)
		if err != nil {
			return SaveResult{}, err
		}
		return SaveResult{Note: note, Seq: existingSeq, Idempotent: true}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return SaveResult{}, err
	}

	// 2. Inspect current head
	var head int
	var currentMD sql.NullString
	err = tx.QueryRow(`
		SELECT n.head, r.md
		FROM notes n JOIN revisions r ON r.note_id = n.id AND r.rev = n.head
		WHERE n.id = ?`, req.NoteID).Scan(&head, &currentMD)
	if errors.Is(err, sql.ErrNoRows) {
		head = 0
	} else if err != nil {
		return SaveResult{}, err
	}

	finalMD := req.MD
	if req.Append && head > 0 && currentMD.Valid {
		if strings.TrimSpace(currentMD.String) == "" {
			finalMD = req.MD
		} else {
			finalMD = strings.TrimRight(currentMD.String, "\n") + "\n\n" + req.MD
		}
	} else if !req.Append && req.BaseRev != head {
		if req.ConflictToProposal {
			propID := NewULID()
			after := req.MD
			items := []ProposalItem{{NoteID: req.NoteID, BaseRev: head, AfterMD: &after}}
			itemsJSON, _ := json.Marshal(items)
			reason := fmt.Sprintf("编辑冲突（提交基于 rev %d，当前已更新到 rev %d）", req.BaseRev, head)
			_, err = tx.Exec(
				`INSERT INTO proposals(id, origin, reason, items_json) VALUES (?, ?, ?, ?)`,
				propID, "conflict:"+req.Origin, reason, string(itemsJSON),
			)
			if err != nil {
				return SaveResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return SaveResult{}, err
			}
			return SaveResult{
				Conflict:   true,
				ProposalID: propID,
				CurrentRev: head,
				CurrentMD:  currentMD.String,
			}, nil
		}
		return SaveResult{
			Conflict:   true,
			CurrentRev: head,
			CurrentMD:  currentMD.String,
		}, ErrStaleRevision
	}

	now := time.Now().Unix()
	res, err := tx.Exec(
		`INSERT INTO commits(op_id, request_hash, approved_by, created_at) VALUES (?, ?, 'human', ?)`,
		req.OpID, reqHash, now,
	)
	if err != nil {
		return SaveResult{}, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return SaveResult{}, err
	}

	newRev := head + 1
	_, err = tx.Exec(
		`INSERT INTO revisions(note_id, rev, seq, md, origin) VALUES (?, ?, ?, ?, ?)`,
		req.NoteID, newRev, seq, finalMD, req.Origin,
	)
	if err != nil {
		return SaveResult{}, err
	}

	if err := syncDerivedTx(tx, req.NoteID, &finalMD, now); err != nil {
		return SaveResult{}, err
	}

	note, err := getNoteTx(tx, req.NoteID)
	if err != nil {
		return SaveResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SaveResult{}, err
	}
	s.notifyChange(seq)
	return SaveResult{Note: note, Seq: seq}, nil
}

// DeleteNote appends a NULL tombstone revision (reversible via UndoCommit).
func (s *Store) DeleteNote(noteID string, baseRev int, opID, origin string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !reSafeID.MatchString(noteID) {
		return 0, fmt.Errorf("%w: invalid note_id", ErrInvalidInput)
	}
	if opID == "" {
		opID = NewULID()
	}
	if origin == "" {
		origin = "human"
	}
	reqHash := hashRequest(map[string]any{
		"action":  "delete",
		"note_id": noteID,
		"base":    baseRev,
	})

	tx, err := beginImmediate(s.db)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingSeq int64
	var existingHash string
	err = tx.QueryRow("SELECT seq, request_hash FROM commits WHERE op_id = ?", opID).Scan(&existingSeq, &existingHash)
	if err == nil {
		if existingHash != reqHash {
			return 0, ErrOpIDConflict
		}
		return existingSeq, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}

	var head int
	err = tx.QueryRow("SELECT head FROM notes WHERE id = ?", noteID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	} else if err != nil {
		return 0, err
	}
	if baseRev > 0 && baseRev != head {
		return 0, ErrStaleRevision
	}

	now := time.Now().Unix()
	res, err := tx.Exec(
		`INSERT INTO commits(op_id, request_hash, approved_by, created_at) VALUES (?, ?, 'human', ?)`,
		opID, reqHash, now,
	)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(
		`INSERT INTO revisions(note_id, rev, seq, md, origin) VALUES (?, ?, ?, NULL, ?)`,
		noteID, head+1, seq, origin,
	)
	if err != nil {
		return 0, err
	}
	if err := syncDerivedTx(tx, noteID, nil, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.notifyChange(seq)
	return seq, nil
}

// TogglePin updates the local pinned flag on a live note.
func (s *Store) TogglePin(noteID string, pinned bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := 0
	if pinned {
		v = 1
	}
	res, err := s.db.Exec(`UPDATE fts_map SET pinned = ? WHERE note_id = ?`, v, noteID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ToggleTodo flips a checkbox / #todo line inside a note as a clean human revision.
func (s *Store) ToggleTodo(noteID string, lineNo int, opID string) (*Note, error) {
	note, err := s.GetNote(noteID)
	if err != nil {
		return nil, err
	}
	updated, ok := ToggleCheckboxLine(note.MD, lineNo)
	if !ok {
		return nil, fmt.Errorf("%w: line %d is not a toggleable todo", ErrInvalidInput, lineNo)
	}
	res, err := s.SaveNote(SaveRequest{
		NoteID:  noteID,
		OpID:    opID,
		BaseRev: note.Rev,
		MD:      updated,
		Origin:  "human:todo-toggle",
	})
	if err != nil {
		return nil, err
	}
	return res.Note, nil
}

// CreateProposal queues a staged batch proposal (from an Agent, clip, or conflict).
// Agents can ONLY call this; they can never approve or write commits directly.
func (s *Store) CreateProposal(origin, reason string, items []ProposalItem) (*Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	origin = SanitizeOrigin(origin)
	if origin == "" {
		return nil, fmt.Errorf("%w: origin required", ErrInvalidInput)
	}
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("%w: reason required", ErrInvalidInput)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: at least one item required", ErrInvalidInput)
	}

	seen := map[string]struct{}{}
	normalized := make([]ProposalItem, 0, len(items))
	for _, it := range items {
		if it.NoteID == "" {
			it.NoteID = NewULID()
		}
		if !reSafeID.MatchString(it.NoteID) {
			return nil, fmt.Errorf("%w: invalid note_id %q", ErrInvalidInput, it.NoteID)
		}
		if it.BaseRev < 0 {
			return nil, fmt.Errorf("%w: negative base_rev", ErrInvalidInput)
		}
		if _, dup := seen[it.NoteID]; dup {
			return nil, fmt.Errorf("%w: duplicate note_id %q in proposal", ErrInvalidInput, it.NoteID)
		}
		seen[it.NoteID] = struct{}{}
		normalized = append(normalized, it)
	}

	propID := NewULID()
	itemsJSON, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	_, err = s.db.Exec(
		`INSERT INTO proposals(id, origin, reason, items_json, created_at) VALUES (?, ?, ?, ?, ?)`,
		propID, origin, reason, string(itemsJSON), now,
	)
	if err != nil {
		return nil, err
	}
	return s.getProposalLocked(propID)
}

// ApproveProposal atomically applies all items from the stored proposal.
// Fails atomically if ANY item's base_rev no longer matches current head.
func (s *Store) ApproveProposal(proposalID, opID string) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if opID == "" {
		opID = NewULID()
	}
	reqHash := hashRequest(map[string]any{
		"action":      "approve_proposal",
		"proposal_id": proposalID,
	})

	tx, err := beginImmediate(s.db)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingSeq int64
	var existingHash string
	err = tx.QueryRow("SELECT seq, request_hash FROM commits WHERE op_id = ?", opID).Scan(&existingSeq, &existingHash)
	if err == nil {
		if existingHash != reqHash {
			return 0, false, ErrOpIDConflict
		}
		return existingSeq, true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}

	var origin, itemsJSON string
	var rejectedAt sql.NullInt64
	err = tx.QueryRow(`SELECT origin, items_json, rejected_at FROM proposals WHERE id = ?`, proposalID).
		Scan(&origin, &itemsJSON, &rejectedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, ErrNotFound
	} else if err != nil {
		return 0, false, err
	}
	if rejectedAt.Valid {
		return 0, false, ErrProposalClosed
	}
	var alreadySeq int64
	if err := tx.QueryRow(`SELECT seq FROM commits WHERE proposal_id = ?`, proposalID).Scan(&alreadySeq); err == nil {
		return 0, false, ErrProposalClosed
	}

	var items []ProposalItem
	if err := json.Unmarshal([]byte(itemsJSON), &items); err != nil {
		return 0, false, err
	}

	// Verify ALL base_rev match current heads before mutating anything
	for _, it := range items {
		var head int
		err := tx.QueryRow(`SELECT head FROM notes WHERE id = ?`, it.NoteID).Scan(&head)
		if errors.Is(err, sql.ErrNoRows) {
			head = 0
		} else if err != nil {
			return 0, false, err
		}
		if head != it.BaseRev {
			return 0, false, fmt.Errorf("%w: note %s expected rev %d, currently %d", ErrStaleRevision, it.NoteID, it.BaseRev, head)
		}
	}

	now := time.Now().Unix()
	res, err := tx.Exec(
		`INSERT INTO commits(op_id, request_hash, approved_by, proposal_id, created_at) VALUES (?, ?, 'human', ?, ?)`,
		opID, reqHash, proposalID, now,
	)
	if err != nil {
		return 0, false, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, false, err
	}

	for _, it := range items {
		newRev := it.BaseRev + 1
		var mdVal any
		if it.AfterMD != nil {
			mdVal = *it.AfterMD
		}
		if _, err := tx.Exec(
			`INSERT INTO revisions(note_id, rev, seq, md, origin) VALUES (?, ?, ?, ?, ?)`,
			it.NoteID, newRev, seq, mdVal, origin,
		); err != nil {
			return 0, false, err
		}
		if err := syncDerivedTx(tx, it.NoteID, it.AfterMD, now); err != nil {
			return 0, false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	s.notifyChange(seq)
	return seq, false, nil
}

// RejectProposal marks a pending proposal as permanently rejected.
func (s *Store) RejectProposal(proposalID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().Unix()
	res, err := s.db.Exec(`UPDATE proposals SET rejected_at = ? WHERE id = ?`, now, proposalID)
	if err != nil {
		if strings.Contains(err.Error(), "proposal locked") {
			return ErrProposalClosed
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UndoCommit safely reverses a commit batch.
// If every touched note is still at the exact revision created by targetSeq,
// it appends a reverse commit immediately.
// If ANY touched note was subsequently edited by a human, it refuses to
// overwrite human edits and instead creates a reverse Proposal for review.
func (s *Store) UndoCommit(targetSeq int64, opID string) (UndoResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if opID == "" {
		opID = NewULID()
	}
	reqHash := hashRequest(map[string]any{
		"action":     "undo_commit",
		"target_seq": targetSeq,
	})

	tx, err := beginImmediate(s.db)
	if err != nil {
		return UndoResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingSeq int64
	var existingHash string
	err = tx.QueryRow("SELECT seq, request_hash FROM commits WHERE op_id = ?", opID).Scan(&existingSeq, &existingHash)
	if err == nil {
		if existingHash != reqHash {
			return UndoResult{}, ErrOpIDConflict
		}
		return UndoResult{Undone: true, Seq: existingSeq, Idempotent: true}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return UndoResult{}, err
	}

	var alreadyUndoSeq int64
	if err := tx.QueryRow(`SELECT seq FROM commits WHERE undo_of = ?`, targetSeq).Scan(&alreadyUndoSeq); err == nil {
		return UndoResult{}, ErrAlreadyUndone
	}

	rows, err := tx.Query(`SELECT note_id, rev FROM revisions WHERE seq = ? ORDER BY note_id`, targetSeq)
	if err != nil {
		return UndoResult{}, err
	}
	type revEntry struct {
		noteID string
		rev    int
	}
	var entries []revEntry
	for rows.Next() {
		var e revEntry
		if err := rows.Scan(&e.noteID, &e.rev); err != nil {
			_ = rows.Close()
			return UndoResult{}, err
		}
		entries = append(entries, e)
	}
	_ = rows.Close()
	if len(entries) == 0 {
		return UndoResult{}, ErrNotFound
	}

	type restorePlan struct {
		noteID  string
		head    int
		prevMD  *string
		drifted bool
	}
	var plans []restorePlan
	var drifted []string

	for _, e := range entries {
		var head int
		if err := tx.QueryRow(`SELECT head FROM notes WHERE id = ?`, e.noteID).Scan(&head); err != nil {
			return UndoResult{}, err
		}
		var prevMD *string
		if e.rev > 1 {
			var ns sql.NullString
			if err := tx.QueryRow(`SELECT md FROM revisions WHERE note_id = ? AND rev = ?`, e.noteID, e.rev-1).Scan(&ns); err != nil {
				return UndoResult{}, err
			}
			if ns.Valid {
				val := ns.String
				prevMD = &val
			}
		}
		isDrifted := head != e.rev
		if isDrifted {
			drifted = append(drifted, e.noteID)
		}
		plans = append(plans, restorePlan{
			noteID:  e.noteID,
			head:    head,
			prevMD:  prevMD,
			drifted: isDrifted,
		})
	}

	now := time.Now().Unix()
	if len(drifted) > 0 {
		propID := NewULID()
		propItems := make([]ProposalItem, 0, len(plans))
		for _, p := range plans {
			propItems = append(propItems, ProposalItem{
				NoteID:  p.noteID,
				BaseRev: p.head,
				AfterMD: p.prevMD,
			})
		}
		itemsJSON, _ := json.Marshal(propItems)
		reason := fmt.Sprintf("撤销批次 #%d 时有 %d 篇笔记已被后续修改，已安全转为待审批反向提案", targetSeq, len(drifted))
		if _, err := tx.Exec(
			`INSERT INTO proposals(id, origin, reason, items_json, created_at) VALUES (?, 'undo-conflict', ?, ?, ?)`,
			propID, reason, string(itemsJSON), now,
		); err != nil {
			return UndoResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return UndoResult{}, err
		}
		return UndoResult{
			Undone:       false,
			ProposalID:   propID,
			DriftedNotes: drifted,
		}, nil
	}

	res, err := tx.Exec(
		`INSERT INTO commits(op_id, request_hash, approved_by, undo_of, created_at) VALUES (?, ?, 'human', ?, ?)`,
		opID, reqHash, targetSeq, now,
	)
	if err != nil {
		return UndoResult{}, err
	}
	undoSeq, err := res.LastInsertId()
	if err != nil {
		return UndoResult{}, err
	}

	for _, p := range plans {
		var mdVal any
		if p.prevMD != nil {
			mdVal = *p.prevMD
		}
		if _, err := tx.Exec(
			`INSERT INTO revisions(note_id, rev, seq, md, origin) VALUES (?, ?, ?, ?, 'human:undo')`,
			p.noteID, p.head+1, undoSeq, mdVal,
		); err != nil {
			return UndoResult{}, err
		}
		if err := syncDerivedTx(tx, p.noteID, p.prevMD, now); err != nil {
			return UndoResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return UndoResult{}, err
	}
	s.notifyChange(undoSeq)
	return UndoResult{Undone: true, Seq: undoSeq}, nil
}

// GetNote returns a live note by ID.
func (s *Store) GetNote(id string) (*Note, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return getNoteQueryer(s.db, id)
}

func getNoteTx(tx *sql.Tx, id string) (*Note, error) {
	return getNoteQueryer(tx, id)
}

type rowQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

func getNoteQueryer(q rowQueryer, id string) (*Note, error) {
	var n Note
	var pinned int
	err := q.QueryRow(`
		SELECT l.id, l.rev, l.seq, coalesce(f.title, ''), l.md, l.origin, coalesce(f.pinned, 0), l.updated_at
		FROM live l
		LEFT JOIN fts_map f ON f.note_id = l.id
		WHERE l.id = ?`, id).
		Scan(&n.ID, &n.Rev, &n.Seq, &n.Title, &n.MD, &n.Origin, &pinned, &n.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if n.Title == "" {
		n.Title = ExtractTitle(n.MD)
	}
	n.Pinned = pinned != 0
	return &n, nil
}

// ListNotes returns live notes ordered by pinned DESC, seq DESC.
func (s *Store) ListNotes(limit, offset int) ([]NoteSummary, error) {
	return s.ListNotesFiltered("", limit, offset)
}

// ListNotesFiltered returns live notes optionally filtered by kind ("human" = non-doc-*, "doc" = doc-*).
func (s *Store) ListNotesFiltered(kind string, limit, offset int) ([]NoteSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where := ""
	switch kind {
	case "human":
		where = "WHERE l.id NOT LIKE 'doc-%'"
	case "doc":
		where = "WHERE l.id LIKE 'doc-%'"
	}
	rows, err := s.db.Query(`
		SELECT l.id, l.rev, l.seq, coalesce(f.title, ''), l.md, l.origin, coalesce(f.pinned, 0), l.updated_at
		FROM live l
		LEFT JOIN fts_map f ON f.note_id = l.id
		`+where+`
		ORDER BY coalesce(f.pinned, 0) DESC, l.seq DESC
		LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]NoteSummary, 0)
	for rows.Next() {
		var ns NoteSummary
		var md string
		var pinned int
		if err := rows.Scan(&ns.ID, &ns.Rev, &ns.Seq, &ns.Title, &md, &ns.Origin, &pinned, &ns.UpdatedAt); err != nil {
			return nil, err
		}
		if ns.Title == "" {
			ns.Title = ExtractTitle(md)
		}
		ns.Pinned = pinned != 0
		_, bodyNoFM, _ := SplitFrontmatter(md)
		bodyForSnippet := strings.TrimSpace(bodyNoFM)
		if nl := strings.IndexByte(bodyForSnippet, '\n'); nl >= 0 {
			first := strings.TrimSpace(strings.TrimLeft(bodyForSnippet[:nl], "# "))
			if first == ns.Title {
				bodyForSnippet = strings.TrimSpace(bodyForSnippet[nl+1:])
			}
		}
		ns.Snippet = cjk.Snippet(bodyForSnippet, "", 120)
		out = append(out, ns)
	}
	return out, rows.Err()
}

// Search performs contentless CJK-spaced FTS5 search with BM25 ranking.
func (s *Store) Search(query string, limit int) ([]SearchHit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	ftsQ := cjk.BuildFTSQuery(query)
	if ftsQ == "" {
		return []SearchHit{}, nil
	}

	rows, err := s.db.Query(`
		SELECT l.id, l.rev, f.title, l.md, l.origin, l.updated_at, bm25(notes_fts, 4.0, 1.0) AS score
		FROM notes_fts
		JOIN fts_map f ON f.rowid = notes_fts.rowid
		JOIN live l ON l.id = f.note_id
		WHERE notes_fts MATCH ?
		ORDER BY score ASC, l.seq DESC
		LIMIT ?`, ftsQ, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits := make([]SearchHit, 0)
	for rows.Next() {
		var h SearchHit
		var md string
		if err := rows.Scan(&h.ID, &h.Rev, &h.Title, &md, &h.Origin, &h.UpdatedAt, &h.Score); err != nil {
			return nil, err
		}
		h.Snippet = cjk.Snippet(md, query, 140)
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// ListItems returns derived #todo, #done, or #decision items from personal (non-doc-*) notes.
// Auto-published agent reports (doc-*) are excluded so report checklists never flood Today Focus
// or lock automated report updates via accidental checkbox edits.
func (s *Store) ListItems(kind string, limit int) ([]ItemRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if kind != "" {
		rows, err = s.db.Query(`
			SELECT i.note_id, coalesce(f.title, i.note_id), i.line_no, i.kind, i.text, i.updated_at
			FROM note_items i
			LEFT JOIN fts_map f ON f.note_id = i.note_id
			WHERE i.kind = ? AND i.note_id NOT LIKE 'doc-%'
			ORDER BY i.updated_at DESC, i.line_no ASC
			LIMIT ?`, kind, limit)
	} else {
		rows, err = s.db.Query(`
			SELECT i.note_id, coalesce(f.title, i.note_id), i.line_no, i.kind, i.text, i.updated_at
			FROM note_items i
			LEFT JOIN fts_map f ON f.note_id = i.note_id
			WHERE i.kind IN ('todo', 'decision') AND i.note_id NOT LIKE 'doc-%'
			ORDER BY i.updated_at DESC, i.line_no ASC
			LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ItemRow, 0)
	for rows.Next() {
		var r ItemRow
		if err := rows.Scan(&r.NoteID, &r.NoteTitle, &r.LineNo, &r.Kind, &r.Text, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetBacklinks returns live notes referencing noteID or noteTitle via [[wikilinks]].
func (s *Store) GetBacklinks(noteID, noteTitle string) ([]Backlink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
		SELECT DISTINCT l.from_id, coalesce(f.title, l.from_id), coalesce(f.updated_at, 0)
		FROM note_links l
		JOIN live lv ON lv.id = l.from_id
		LEFT JOIN fts_map f ON f.note_id = l.from_id
		WHERE l.from_id <> ? AND (l.to_target = ? OR (? <> '' AND l.to_target = ?))
		ORDER BY coalesce(f.updated_at, 0) DESC`, noteID, noteID, noteTitle, noteTitle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Backlink, 0)
	for rows.Next() {
		var b Backlink
		if err := rows.Scan(&b.FromID, &b.FromTitle, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ListRevisions returns revision history for a note (newest first).
func (s *Store) ListRevisions(noteID string, limit int) ([]Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.db.Query(`
		SELECT r.note_id, r.rev, r.seq, r.md, r.origin, c.created_at
		FROM revisions r
		JOIN commits c ON c.seq = r.seq
		WHERE r.note_id = ?
		ORDER BY r.rev DESC
		LIMIT ?`, noteID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Revision, 0)
	for rows.Next() {
		var r Revision
		var ns sql.NullString
		if err := rows.Scan(&r.NoteID, &r.Rev, &r.Seq, &ns, &r.Origin, &r.CreatedAt); err != nil {
			return nil, err
		}
		if ns.Valid {
			val := ns.String
			r.MD = &val
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListProposals lists proposals with enriched before/after diff metadata.
func (s *Store) ListProposals(statusFilter string, limit int) ([]Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id FROM proposals ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()

	out := make([]Proposal, 0, len(ids))
	for _, id := range ids {
		p, err := s.getProposalLocked(id)
		if err != nil {
			return nil, err
		}
		if statusFilter != "" && statusFilter != "all" && p.Status != statusFilter {
			continue
		}
		out = append(out, *p)
	}
	return out, nil
}

func (s *Store) GetProposal(id string) (*Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getProposalLocked(id)
}

func (s *Store) getProposalLocked(id string) (*Proposal, error) {
	var p Proposal
	var itemsJSON string
	var rejectedAt sql.NullInt64
	var commitSeq sql.NullInt64
	var undoneSeq sql.NullInt64

	err := s.db.QueryRow(`
		SELECT p.id, p.origin, p.reason, p.items_json, p.created_at, p.rejected_at,
		       c.seq, u.seq
		FROM proposals p
		LEFT JOIN commits c ON c.proposal_id = p.id
		LEFT JOIN commits u ON u.undo_of = c.seq
		WHERE p.id = ?`, id).
		Scan(&p.ID, &p.Origin, &p.Reason, &itemsJSON, &p.CreatedAt, &rejectedAt, &commitSeq, &undoneSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	switch {
	case commitSeq.Valid:
		p.Status = "accepted"
		v := commitSeq.Int64
		p.CommitSeq = &v
		if undoneSeq.Valid {
			uv := undoneSeq.Int64
			p.UndoneSeq = &uv
		}
	case rejectedAt.Valid:
		p.Status = "rejected"
		v := rejectedAt.Int64
		p.RejectedAt = &v
	default:
		p.Status = "pending"
	}

	var rawItems []ProposalItem
	if err := json.Unmarshal([]byte(itemsJSON), &rawItems); err != nil {
		return nil, err
	}

	p.Items = make([]ProposalItemDiff, 0, len(rawItems))
	for _, it := range rawItems {
		d := ProposalItemDiff{
			NoteID:  it.NoteID,
			BaseRev: it.BaseRev,
			AfterMD: it.AfterMD,
		}
		var head int
		var curMD sql.NullString
		err := s.db.QueryRow(`
			SELECT n.head, r.md
			FROM notes n JOIN revisions r ON r.note_id = n.id AND r.rev = n.head
			WHERE n.id = ?`, it.NoteID).Scan(&head, &curMD)
		if errors.Is(err, sql.ErrNoRows) {
			head = 0
		} else if err != nil {
			return nil, err
		}
		d.CurrentRev = head
		if p.Status == "pending" {
			d.Stale = head != it.BaseRev
		}
		if it.BaseRev > 0 {
			var baseMD sql.NullString
			if err := s.db.QueryRow(`SELECT md FROM revisions WHERE note_id = ? AND rev = ?`, it.NoteID, it.BaseRev).Scan(&baseMD); err == nil && baseMD.Valid {
				val := baseMD.String
				d.BeforeMD = &val
			}
		}
		switch {
		case it.AfterMD != nil && *it.AfterMD != "":
			d.Title = ExtractTitle(*it.AfterMD)
		case d.BeforeMD != nil:
			d.Title = ExtractTitle(*d.BeforeMD)
		default:
			d.Title = it.NoteID
		}
		p.Items = append(p.Items, d)
	}
	return &p, nil
}

// Changes returns notes whose latest head changed after composite cursor (sinceSeq, afterID).
// Using a composite (seq, note_id) cursor guarantees zero skipped notes even when a single
// batch commit touches thousands of notes sharing the same seq.
func (s *Store) Changes(sinceSeq int64, afterID string, limit int) (ChangesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var latestSeq int64
	_ = s.db.QueryRow(`SELECT coalesce(max(seq), 0) FROM commits`).Scan(&latestSeq)

	rows, err := s.db.Query(`
		SELECT n.id, n.head, r.seq, r.md, r.origin, c.created_at, coalesce(f.pinned, 0)
		FROM notes n
		JOIN revisions r ON r.note_id = n.id AND r.rev = n.head
		JOIN commits c ON c.seq = r.seq
		LEFT JOIN fts_map f ON f.note_id = n.id
		WHERE (r.seq > ?) OR (r.seq = ? AND n.id > ?)
		ORDER BY r.seq ASC, n.id ASC
		LIMIT ?`, sinceSeq, sinceSeq, afterID, limit+1)
	if err != nil {
		return ChangesResponse{}, err
	}
	defer rows.Close()

	out := make([]ChangeRecord, 0, limit)
	hasMore := false
	for rows.Next() {
		var rec ChangeRecord
		var md sql.NullString
		var pinned int
		if err := rows.Scan(&rec.ID, &rec.Rev, &rec.Seq, &md, &rec.Origin, &rec.UpdatedAt, &pinned); err != nil {
			return ChangesResponse{}, err
		}
		if len(out) == limit {
			hasMore = true
			break
		}
		rec.Pinned = pinned != 0
		if !md.Valid {
			rec.Deleted = true
		} else {
			rec.MD = md.String
			rec.Title = ExtractTitle(rec.MD)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return ChangesResponse{}, err
	}
	// Release the single SQLite connection before running the pinned_ids query!
	_ = rows.Close()

	nextSeq := sinceSeq
	nextAfterID := afterID
	if len(out) > 0 {
		last := out[len(out)-1]
		nextSeq = last.Seq
		nextAfterID = last.ID
	}
	pinnedIDs := make([]string, 0)
	if pr, err := s.db.Query(`SELECT note_id FROM fts_map WHERE pinned <> 0 ORDER BY note_id ASC`); err == nil {
		for pr.Next() {
			var pid string
			if pr.Scan(&pid) == nil {
				pinnedIDs = append(pinnedIDs, pid)
			}
		}
		_ = pr.Close()
	}
	return ChangesResponse{
		Changes:     out,
		LatestSeq:   latestSeq,
		NextSeq:     nextSeq,
		NextAfterID: nextAfterID,
		HasMore:     hasMore,
		PinnedIDs:   pinnedIDs,
	}, nil
}

// LiveCount returns the number of live (non-deleted) notes.
func (s *Store) LiveCount() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cnt int
	err := s.db.QueryRow(`SELECT count(*) FROM live`).Scan(&cnt)
	return cnt, err
}

// GetMirrorCursor loads the atomically stored composite mirror cursor.
func (s *Store) GetMirrorCursor() (MirrorCursor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	err := s.db.QueryRow(`SELECT value FROM mirror_state WHERE key = 'mirror_cursor'`).Scan(&raw)
	if err == nil {
		var cur MirrorCursor
		if json.Unmarshal([]byte(raw), &cur) == nil {
			return cur, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return MirrorCursor{}, err
	}
	return MirrorCursor{}, nil
}

// SetMirrorCursor atomically persists BOTH (seq, after_id) in a single SQLite row update,
// preventing torn cursors on mid-sync crash or disk error.
func (s *Store) SetMirrorCursor(cur MirrorCursor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`INSERT INTO mirror_state(key, value) VALUES ('mirror_cursor', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		string(raw),
	)
	return err
}

// SaveAsset persists an uploaded image/attachment safely under assetsDir.
func (s *Store) SaveAsset(mime, ext string, data []byte) (*Asset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.assetsDir == "" {
		return nil, fmt.Errorf("%w: assets directory not configured", ErrInvalidInput)
	}
	ext = strings.ToLower(strings.TrimPrefix(ext, "."))
	if !reSafeExt.MatchString(ext) {
		return nil, fmt.Errorf("%w: unsafe asset extension", ErrInvalidInput)
	}
	if len(data) == 0 || len(data) > 20*1024*1024 {
		return nil, fmt.Errorf("%w: asset size out of bounds", ErrInvalidInput)
	}

	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	id := NewULID()
	diskPath := filepath.Join(s.assetsDir, id+"."+ext)
	tmpPath := diskPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, diskPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}

	now := time.Now().Unix()
	_, err := s.db.Exec(
		`INSERT INTO assets(id, sha256, mime, size, ext, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, sumHex, mime, len(data), ext, now,
	)
	if err != nil {
		_ = os.Remove(diskPath)
		return nil, err
	}
	return &Asset{
		ID:        id,
		SHA256:    sumHex,
		MIME:      mime,
		Size:      int64(len(data)),
		Ext:       ext,
		CreatedAt: now,
	}, nil
}

// GetAssetPath resolves an asset ID to its metadata and safe local file path.
func (s *Store) GetAssetPath(id string) (*Asset, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !reSafeID.MatchString(id) {
		return nil, "", ErrNotFound
	}
	var a Asset
	err := s.db.QueryRow(`SELECT id, sha256, mime, size, ext, created_at FROM assets WHERE id = ?`, id).
		Scan(&a.ID, &a.SHA256, &a.MIME, &a.Size, &a.Ext, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	return &a, filepath.Join(s.assetsDir, a.ID+"."+a.Ext), nil
}

// GetMirrorState / SetMirrorState persist background mirror cursors.
func (s *Store) GetMirrorState(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var v string
	err := s.db.QueryRow(`SELECT value FROM mirror_state WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetMirrorState(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO mirror_state(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// Backup performs a consistent online snapshot via SQLite's VACUUM INTO + atomic rename.
func (s *Store) Backup(destPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if destPath == "" {
		return fmt.Errorf("%w: destPath required", ErrInvalidInput)
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return err
	}
	tmpPath := destPath + ".tmp-" + NewULID()
	_ = os.Remove(tmpPath)
	if _, err := s.db.Exec(`VACUUM INTO ?`, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("vacuum into: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// AssetsDir returns the configured local assets directory path.
func (s *Store) AssetsDir() string {
	return s.assetsDir
}

// BackupBundle writes a verified, self-contained restore directory containing
// both an atomic SQLite snapshot (clee.db) and every asset recorded in the DB's
// assets table, verified by exact byte length and SHA-256.
// It stages everything into a sibling temporary directory and only swaps destDir
// atomically AFTER 100% verification succeeds — never corrupting a previous valid backup.
func (s *Store) BackupBundle(destDir string) (int, error) {
	if destDir == "" {
		return 0, fmt.Errorf("%w: destDir required", ErrInvalidInput)
	}
	cleanDest := filepath.Clean(destDir)
	parent := filepath.Dir(cleanDest)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return 0, err
	}

	stageDir := cleanDest + ".staging-" + NewULID()
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return 0, err
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	// Acquire store lock for a consistent snapshot of BOTH clee.db and assets table
	s.mu.Lock()
	if _, err := s.db.Exec(`VACUUM INTO ?`, filepath.Join(stageDir, "clee.db")); err != nil {
		s.mu.Unlock()
		return 0, fmt.Errorf("vacuum into: %w", err)
	}
	rows, err := s.db.Query(`SELECT id, sha256, size, ext FROM assets ORDER BY id ASC`)
	if err != nil {
		s.mu.Unlock()
		return 0, fmt.Errorf("query assets: %w", err)
	}
	type assetCheck struct {
		id     string
		sha256 string
		size   int64
		ext    string
	}
	var expectedAssets []assetCheck
	for rows.Next() {
		var a assetCheck
		if err := rows.Scan(&a.id, &a.sha256, &a.size, &a.ext); err != nil {
			_ = rows.Close()
			s.mu.Unlock()
			return 0, err
		}
		expectedAssets = append(expectedAssets, a)
	}
	_ = rows.Close()
	assetsSrcDir := s.assetsDir
	s.mu.Unlock()

	outAssets := filepath.Join(stageDir, "assets")
	if err := os.MkdirAll(outAssets, 0o700); err != nil {
		return 0, err
	}
	for _, a := range expectedAssets {
		if assetsSrcDir == "" {
			return 0, fmt.Errorf("backup failed: db references asset %s but assetsDir is not configured", a.id)
		}
		srcFile := filepath.Join(assetsSrcDir, a.id+"."+a.ext)
		data, err := os.ReadFile(srcFile)
		if err != nil {
			return 0, fmt.Errorf("backup failed: missing asset %s (%s): %w", a.id, srcFile, err)
		}
		if int64(len(data)) != a.size {
			return 0, fmt.Errorf("backup failed: asset %s size mismatch (got %d, db expects %d)", a.id, len(data), a.size)
		}
		sum := sha256.Sum256(data)
		gotHex := hex.EncodeToString(sum[:])
		if gotHex != a.sha256 {
			return 0, fmt.Errorf("backup failed: asset %s sha256 mismatch (got %s, db expects %s)", a.id, gotHex, a.sha256)
		}
		dstFile := filepath.Join(outAssets, a.id+"."+a.ext)
		if err := os.WriteFile(dstFile, data, 0o600); err != nil {
			return 0, fmt.Errorf("backup failed: write staged asset %s: %w", a.id, err)
		}
	}

	// Atomically replace destDir using single-syscall renameat2(RENAME_EXCHANGE) on Linux
	// so even SIGKILL at any point never leaves destDir missing.
	if err := atomicSwapDir(stageDir, cleanDest); err != nil {
		return 0, err
	}
	cleanupStage = false
	return len(expectedAssets), nil
}

// RebuildDerivedIndexes drops and rebuilds all derived tables from the authoritative live view.
func (s *Store) RebuildDerivedIndexes() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := beginImmediate(s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	pinnedMap := map[string]int{}
	if pr, err := tx.Query(`SELECT note_id, pinned FROM fts_map WHERE pinned <> 0`); err == nil {
		for pr.Next() {
			var id string
			var p int
			if pr.Scan(&id, &p) == nil {
				pinnedMap[id] = p
			}
		}
		_ = pr.Close()
	}

	for _, stmt := range []string{
		`DELETE FROM notes_fts`,
		`DELETE FROM fts_map`,
		`DELETE FROM note_items`,
		`DELETE FROM note_links`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}

	rows, err := tx.Query(`SELECT id, md, updated_at FROM live`)
	if err != nil {
		return err
	}
	type liveRow struct {
		id        string
		md        string
		updatedAt int64
	}
	var all []liveRow
	for rows.Next() {
		var r liveRow
		if err := rows.Scan(&r.id, &r.md, &r.updatedAt); err != nil {
			_ = rows.Close()
			return err
		}
		all = append(all, r)
	}
	_ = rows.Close()

	for _, r := range all {
		md := r.md
		if err := syncDerivedTx(tx, r.id, &md, r.updatedAt); err != nil {
			return err
		}
		if p := pinnedMap[r.id]; p != 0 {
			_, _ = tx.Exec(`UPDATE fts_map SET pinned = ? WHERE note_id = ?`, p, r.id)
		}
	}
	return tx.Commit()
}

func syncDerivedTx(tx *sql.Tx, noteID string, md *string, updatedAt int64) error {
	var oldRowID int64
	err := tx.QueryRow(`SELECT rowid FROM fts_map WHERE note_id = ?`, noteID).Scan(&oldRowID)
	hasOld := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if hasOld {
		if _, err := tx.Exec(`DELETE FROM notes_fts WHERE rowid = ?`, oldRowID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM note_items WHERE note_id = ?`, noteID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM note_links WHERE from_id = ?`, noteID); err != nil {
		return err
	}

	// Tombstone deletion
	if md == nil {
		if hasOld {
			if _, err := tx.Exec(`DELETE FROM fts_map WHERE rowid = ?`, oldRowID); err != nil {
				return err
			}
		}
		return nil
	}

	title := ExtractTitle(*md)
	var rowID int64
	if hasOld {
		if _, err := tx.Exec(`UPDATE fts_map SET title = ?, updated_at = ? WHERE rowid = ?`, title, updatedAt, oldRowID); err != nil {
			return err
		}
		rowID = oldRowID
	} else {
		res, err := tx.Exec(`INSERT INTO fts_map(note_id, title, updated_at) VALUES (?, ?, ?)`, noteID, title, updatedAt)
		if err != nil {
			return err
		}
		rowID, err = res.LastInsertId()
		if err != nil {
			return err
		}
	}

	if _, err := tx.Exec(
		`INSERT INTO notes_fts(rowid, title, body) VALUES (?, ?, ?)`,
		rowID, cjk.IndexText(title), cjk.IndexText(*md),
	); err != nil {
		return err
	}

	items, links := ExtractDerived(*md)
	for _, it := range items {
		if _, err := tx.Exec(
			`INSERT INTO note_items(note_id, line_no, kind, text, updated_at) VALUES (?, ?, ?, ?, ?)`,
			noteID, it.LineNo, it.Kind, it.Text, updatedAt,
		); err != nil {
			return err
		}
	}
	for _, target := range links {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO note_links(from_id, to_target) VALUES (?, ?)`,
			noteID, target,
		); err != nil {
			return err
		}
	}
	return nil
}
