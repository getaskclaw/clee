package mirror

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getaskclaw/clee/internal/store"
)

var reMediaRef = regexp.MustCompile(`/media/([A-Za-z0-9_-]{1,64})`)

type Config struct {
	Dir       string
	Debounce  time.Duration
	GitCommit bool
	GitPush   bool
}

// Worker projects committed SQLite notes to a read-only Markdown directory (and optional Git mirror)
// on a single serialized background queue so writes are never blocked and .git/index.lock never collides.
// Notes marked for Dossier publication (store.IsDossier) are also mirrored cleanly into
// <dir>/dossier/<id>.md without double YAML frontmatter, and automatically withdrawn if unmarked or deleted.
type Worker struct {
	store   *store.Store
	cfg     Config
	trigger chan struct{}
	mu      sync.Mutex
	stopCh  chan struct{}
	doneCh  chan struct{}
}

func New(st *store.Store, cfg Config) *Worker {
	if cfg.Debounce <= 0 {
		cfg.Debounce = 60 * time.Second
	}
	return &Worker{
		store:   st,
		cfg:     cfg,
		trigger: make(chan struct{}, 1),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

func (w *Worker) Start() {
	go w.loop()
	// On startup, trigger an automatic debounced check if the mirror is missing/behind:
	//  1. Unconditionally check for any pending unsynced changes (including tombstones
	//     when liveCnt == 0 after a previous withdrawal of the final dossier note failed).
	//  2. Also trigger auto-rebuild if live notes exist in DB while notes/ is empty.
	if w.cfg.Dir != "" {
		cur, err := w.store.GetMirrorCursor()
		if err != nil {
			return
		}
		if ch, err := w.store.Changes(cur.Seq, cur.AfterID, 1); err == nil && len(ch.Changes) > 0 {
			w.Notify(0)
			return
		}
		notesDir := filepath.Join(w.cfg.Dir, "notes")
		if liveCnt, err := w.store.LiveCount(); err == nil && liveCnt > 0 {
			if !dirHasMarkdownFiles(notesDir) || cur.Seq == 0 {
				w.Notify(0)
			}
		}
	}
}

func (w *Worker) Stop() {
	close(w.stopCh)
	<-w.doneCh
}

// Notify schedules a debounced sync without blocking the caller.
func (w *Worker) Notify(_ int64) {
	select {
	case w.trigger <- struct{}{}:
	default:
	}
}

func (w *Worker) loop() {
	defer close(w.doneCh)
	var timer *time.Timer
	var timerCh <-chan time.Time

	for {
		select {
		case <-w.stopCh:
			if timer != nil {
				timer.Stop()
			}
			_, _ = w.SyncNow(context.Background())
			return
		case <-w.trigger:
			if timer == nil {
				timer = time.NewTimer(w.cfg.Debounce)
				timerCh = timer.C
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(w.cfg.Debounce)
			}
		case <-timerCh:
			timer = nil
			timerCh = nil
			_, _ = w.SyncNow(context.Background())
		}
	}
}

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func dirHasMarkdownFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			return true
		}
	}
	return false
}

// SyncNow projects ALL changes since the atomically stored composite (seq, after_id) cursor
// across as many pages as needed.
//   - If a restored DB has a non-zero cursor but the mirror notes/ dir is empty while live notes exist,
//     it automatically resets the cursor to (0, "") and rebuilds the full mirror cleanly.
//   - File removal errors (including Dossier withdrawals) are NEVER swallowed and abort BEFORE
//     advancing the cursor so a failed withdrawal is retried on the next run.
func (w *Worker) SyncNow(ctx context.Context) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.cfg.Dir == "" {
		return 0, nil
	}
	notesDir := filepath.Join(w.cfg.Dir, "notes")
	dossierDir := filepath.Join(w.cfg.Dir, "dossier")
	assetsOutDir := filepath.Join(w.cfg.Dir, "assets")
	for _, d := range []string{notesDir, dossierDir, assetsOutDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return 0, err
		}
	}

	cur, err := w.store.GetMirrorCursor()
	if err != nil {
		return 0, err
	}

	// Auto-rebuild after restoring clee.db into a fresh mirror directory.
	// Persist the reset zero cursor BEFORE writing any file so a mid-rebuild failure
	// cannot leave notes/ non-empty with the old high-water cursor still on disk.
	if cur.Seq > 0 && !dirHasMarkdownFiles(notesDir) {
		if liveCnt, err := w.store.LiveCount(); err == nil && liveCnt > 0 {
			zeroCur := store.MirrorCursor{Seq: 0, AfterID: ""}
			if err := w.store.SetMirrorCursor(zeroCur); err != nil {
				return 0, fmt.Errorf("persist reset mirror cursor: %w", err)
			}
			cur = zeroCur
		}
	}

	totalSynced := 0
	for {
		resp, err := w.store.Changes(cur.Seq, cur.AfterID, 500)
		if err != nil {
			return totalSynced, err
		}
		if len(resp.Changes) == 0 {
			break
		}

		for _, ch := range resp.Changes {
			notePath := filepath.Join(notesDir, ch.ID+".md")
			dossierPath := filepath.Join(dossierDir, ch.ID+".md")

			if ch.Deleted {
				if err := removeIfExists(notePath); err != nil {
					return totalSynced, fmt.Errorf("remove deleted mirror note %s: %w", ch.ID, err)
				}
				if err := removeIfExists(dossierPath); err != nil {
					return totalSynced, fmt.Errorf("withdraw deleted dossier %s: %w", ch.ID, err)
				}
			} else {
				content := formatMarkdownFile(ch)
				if err := writeAtomic(notePath, []byte(content)); err != nil {
					return totalSynced, err
				}
				allowDossier := store.IsDossier(ch.MD)
				if allowDossier && strings.HasPrefix(ch.ID, "doc-") && !strings.HasPrefix(ch.Origin, "human:") {
					// Zero-HITL auto-published agent reports (doc-*) must NOT auto-promote
					// into dossier/ without human approval/edit.
					info, infoErr := w.store.GetNoteHistoryInfo(ch.ID)
					if infoErr != nil || !info.HasHumanEdit {
						allowDossier = false
					}
				}
				if allowDossier {
					if err := writeAtomic(dossierPath, []byte(content)); err != nil {
						return totalSynced, err
					}
				} else {
					if err := removeIfExists(dossierPath); err != nil {
						return totalSynced, fmt.Errorf("withdraw unmarked dossier %s: %w", ch.ID, err)
					}
				}
				if err := w.mirrorAssets(ch.MD, assetsOutDir); err != nil {
					return totalSynced, err
				}
			}
			totalSynced++
		}

		// Atomically persist BOTH (seq, after_id) in ONE SQLite write ONLY AFTER every file op succeeded
		nextCur := store.MirrorCursor{Seq: resp.NextSeq, AfterID: resp.NextAfterID}
		if err := w.store.SetMirrorCursor(nextCur); err != nil {
			return totalSynced, err
		}
		cur = nextCur
		if !resp.HasMore {
			break
		}
	}

	if totalSynced > 0 && w.cfg.GitCommit {
		if err := w.gitCommit(ctx, totalSynced, cur.Seq); err != nil {
			return totalSynced, err
		}
	}
	return totalSynced, nil
}

func (w *Worker) mirrorAssets(md, assetsOutDir string) error {
	matches := reMediaRef.FindAllStringSubmatch(md, -1)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		asset, srcPath, err := w.store.GetAssetPath(m[1])
		if err != nil {
			continue
		}
		dstPath := filepath.Join(assetsOutDir, asset.ID+"."+asset.Ext)
		if _, err := os.Stat(dstPath); err == nil {
			continue
		}
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("read mirrored asset %s: %w", asset.ID, err)
		}
		if err := writeAtomic(dstPath, data); err != nil {
			return err
		}
	}
	return nil
}

func writeAtomic(target string, data []byte) error {
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func yamlQuote(s string) string {
	// strconv.Quote produces valid YAML 1.2 double-quoted scalars escaping \, ", \n, \r, \t, and control chars.
	return strconv.Quote(s)
}

// formatMarkdownFile merges Clee provenance fields into an existing YAML frontmatter
// block if present (avoiding double frontmatter that breaks Dossier compilers),
// or prepends a clean single YAML frontmatter block otherwise.
// All free-text scalar values (title, clee_origin) are strictly YAML-quoted so colons,
// trailing backslashes, or newlines can never corrupt or inject YAML keys.
func formatMarkdownFile(ch store.ChangeRecord) string {
	safeOrigin := store.SanitizeOrigin(ch.Origin)
	fm, body, hasFM := store.SplitFrontmatter(ch.MD)
	if hasFM {
		var kept []string
		skippingCleeBlock := false
		for _, line := range strings.Split(fm, "\n") {
			isIndented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
			if skippingCleeBlock {
				if isIndented || strings.TrimSpace(line) == "" {
					continue
				}
				skippingCleeBlock = false
			}
			if !isIndented && len(line) > 0 {
				lower := strings.ToLower(line)
				if strings.HasPrefix(lower, "clee_id:") ||
					strings.HasPrefix(lower, "clee_rev:") ||
					strings.HasPrefix(lower, "clee_seq:") ||
					strings.HasPrefix(lower, "clee_origin:") ||
					strings.HasPrefix(lower, "clee_updated_at:") {
					skippingCleeBlock = true
					continue
				}
			}
			kept = append(kept, line)
		}
		meta := []string{
			fmt.Sprintf("clee_id: %s", yamlQuote(ch.ID)),
			fmt.Sprintf("clee_rev: %d", ch.Rev),
			fmt.Sprintf("clee_seq: %d", ch.Seq),
			fmt.Sprintf("clee_origin: %s", yamlQuote(safeOrigin)),
			fmt.Sprintf("clee_updated_at: %d", ch.UpdatedAt),
		}
		merged := strings.Trim(strings.Join(kept, "\n"), "\r\n")
		if merged != "" {
			merged += "\n"
		}
		merged += strings.Join(meta, "\n")
		return fmt.Sprintf("---\n%s\n---\n%s\n", merged, strings.TrimRight(body, "\n"))
	}

	return fmt.Sprintf(
		"---\nclee_id: %s\nclee_rev: %d\nclee_seq: %d\ntitle: %s\nclee_origin: %s\nclee_updated_at: %d\n---\n\n%s\n",
		yamlQuote(ch.ID), ch.Rev, ch.Seq, yamlQuote(ch.Title), yamlQuote(safeOrigin), ch.UpdatedAt, strings.TrimRight(ch.MD, "\n"),
	)
}

func (w *Worker) gitCommit(ctx context.Context, count int, maxSeq int64) error {
	if _, err := os.Stat(filepath.Join(w.cfg.Dir, ".git")); os.IsNotExist(err) {
		if err := runGit(ctx, w.cfg.Dir, "init", "-b", "main"); err != nil {
			return err
		}
	}
	if err := runGit(ctx, w.cfg.Dir, "add", "-A"); err != nil {
		return err
	}
	statusOut, err := exec.CommandContext(ctx, "git", "-C", w.cfg.Dir, "status", "--porcelain").Output()
	if err != nil || len(strings.TrimSpace(string(statusOut))) == 0 {
		return nil
	}
	msg := fmt.Sprintf("mirror: %d note(s) through seq %d", count, maxSeq)
	if err := runGit(ctx, w.cfg.Dir,
		"-c", "user.name=cleed-mirror",
		"-c", "user.email=cleed@local",
		"commit", "-m", msg,
	); err != nil {
		return err
	}
	if w.cfg.GitPush {
		if err := runGit(ctx, w.cfg.Dir, "push", "origin", "HEAD"); err != nil {
			return err
		}
	}
	return nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return nil
}
