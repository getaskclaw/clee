package autopub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// SpoolItem represents a queued candidate Markdown file awaiting debounced Smart Filter + publish.
type SpoolItem struct {
	Path             string     `json:"path"`
	Origin           string     `json:"origin"`
	Source           SourceKind `json:"source"`
	MentionedInReply bool       `json:"mentioned_in_reply"`
	FlushNow         bool       `json:"flush_now"`
	UpdatedAtMs      int64      `json:"updated_at_ms"`
	FirstQueuedMs    int64      `json:"first_queued_ms,omitempty"`
}

// DefaultSpoolDir returns ~/.cache/clee/spool.
func DefaultSpoolDir() string {
	home, _ := os.UserHomeDir()
	if home == "" {
		return filepath.Join(os.TempDir(), "clee-spool")
	}
	return filepath.Join(home, ".cache", "clee", "spool")
}

func spoolKey(absPath string) string {
	sum := sha256.Sum256([]byte(absPath))
	return hex.EncodeToString(sum[:8]) + ".json"
}

func withSpoolLock(spoolDir string, fn func() error) error {
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return err
	}
	lockPath := filepath.Join(spoolDir, "spool.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := flockExclusive(f, false); err != nil {
		return err
	}
	defer flockUnlock(f)
	return fn()
}

// Enqueue writes or merges a SpoolItem atomically under spool.lock in < 2ms (never blocks Agent tool calls).
func Enqueue(spoolDir string, item SpoolItem) error {
	if spoolDir == "" {
		spoolDir = DefaultSpoolDir()
	}
	abs, err := filepath.Abs(item.Path)
	if err != nil {
		return err
	}
	item.Path = filepath.Clean(abs)
	if item.UpdatedAtMs == 0 {
		item.UpdatedAtMs = time.Now().UnixMilli()
	}
	if item.FirstQueuedMs == 0 {
		item.FirstQueuedMs = item.UpdatedAtMs
	}
	return withSpoolLock(spoolDir, func() error {
		dest := filepath.Join(spoolDir, spoolKey(item.Path))
		// Merge with existing entry so MentionedInReply / FlushNow / FirstQueuedMs survive across writes
		if prevRaw, err := os.ReadFile(dest); err == nil {
			var prev SpoolItem
			if json.Unmarshal(prevRaw, &prev) == nil {
				if prev.MentionedInReply {
					item.MentionedInReply = true
				}
				if prev.FlushNow {
					item.FlushNow = true
				}
				if prev.Source == SourceHookReply && item.Source != SourceHookReply {
					item.Source = SourceHookReply
				}
				if item.Origin == "" {
					item.Origin = prev.Origin
				}
				if prev.FirstQueuedMs > 0 && prev.FirstQueuedMs < item.FirstQueuedMs {
					item.FirstQueuedMs = prev.FirstQueuedMs
				}
			}
		}
		b, err := json.Marshal(item)
		if err != nil {
			return err
		}
		tmp := dest + fmt.Sprintf(".tmp.%d", os.Getpid())
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, dest)
	})
}

// PromoteSpoolFlushNow marks all currently queued spool entries as FlushNow=true under spool.lock.
// Called on Stop / on_session_end even when the hook payload itself carries no paths.
func PromoteSpoolFlushNow(spoolDir string) int {
	if spoolDir == "" {
		spoolDir = DefaultSpoolDir()
	}
	promoted := 0
	_ = withSpoolLock(spoolDir, func() error {
		entries, err := os.ReadDir(spoolDir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			full := filepath.Join(spoolDir, e.Name())
			raw, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			var item SpoolItem
			if err := json.Unmarshal(raw, &item); err != nil || item.Path == "" {
				continue
			}
			if !item.FlushNow {
				item.FlushNow = true
				if b, err := json.Marshal(item); err == nil {
					tmp := full + fmt.Sprintf(".tmp.%d", os.Getpid())
					if os.WriteFile(tmp, b, 0o600) == nil && os.Rename(tmp, full) == nil {
						promoted++
					}
				}
			} else {
				promoted++
			}
		}
		return nil
	})
	return promoted
}

// IsWatchDaemonAlive checks whether `clee watch` currently holds watch.lock in spoolDir.
func IsWatchDaemonAlive(spoolDir string) bool {
	if spoolDir == "" {
		spoolDir = DefaultSpoolDir()
	}
	lockPath := filepath.Join(spoolDir, "watch.lock")
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := flockExclusive(f, true); err != nil {
		return true // lock held by live watch daemon
	}
	flockUnlock(f)
	return false
}

// TriggerBackgroundFlush ensures queued spool items are published even if `clee-watch.service` is not running.
func TriggerBackgroundFlush(spoolDir string) {
	if spoolDir == "" {
		spoolDir = DefaultSpoolDir()
	}
	if IsWatchDaemonAlive(spoolDir) {
		return // live clee-watch daemon polls spool every second
	}
	exe, err := os.Executable()
	if err != nil || exe == "" || strings.HasSuffix(exe, ".test") {
		return
	}
	cmd := exec.Command(exe, "flush", "--spool-dir", spoolDir)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	detachCommand(cmd)
	_ = cmd.Start()
}

type claimedSpool struct {
	inflightPath string
	item         SpoolItem
}

// FlushSpool processes ready spool entries safely without losing concurrent Enqueue updates.
// Claim phase renames ready .json -> .inflight.<pid>.<seq> under spool.lock so any concurrent
// Enqueue writes a brand-new .json that is preserved untouched for the next cycle.
// Returns (processedCount, remainingCount).
func FlushSpool(ctx context.Context, spoolDir string, cfg TransportConfig, debounce time.Duration, logOut io.Writer) (int, int) {
	if spoolDir == "" {
		spoolDir = DefaultSpoolDir()
	}
	nowMs := time.Now().UnixMilli()
	debounceMs := debounce.Milliseconds()

	var claimed []claimedSpool
	remaining := 0

	_ = withSpoolLock(spoolDir, func() error {
		entries, err := os.ReadDir(spoolDir)
		if err != nil {
			return err
		}
		seq := 0
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			full := filepath.Join(spoolDir, name)
			// Reclaim or clean up stale .inflight files left behind by a crashed process (> 2m old)
			if strings.Contains(name, ".inflight.") {
				if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 2*time.Minute {
					_ = os.Remove(full)
				}
				continue
			}
			if !strings.HasSuffix(name, ".json") {
				continue
			}
			raw, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			var item SpoolItem
			if err := json.Unmarshal(raw, &item); err != nil || item.Path == "" {
				_ = os.Remove(full)
				continue
			}
			if !item.FlushNow && debounceMs > 0 && nowMs-item.UpdatedAtMs < debounceMs {
				remaining++
				continue
			}
			seq++
			inflight := fmt.Sprintf("%s.inflight.%d.%d", full, os.Getpid(), seq)
			if err := os.Rename(full, inflight); err != nil {
				continue
			}
			claimed = append(claimed, claimedSpool{inflightPath: inflight, item: item})
		}
		return nil
	})

	processed := 0
	for _, cl := range claimed {
		processed++
		item := cl.item
		dec := Evaluate(item.Path, FilterOptions{
			Source:           item.Source,
			MentionedInReply: item.MentionedInReply,
			CheckGit:         true,
		})
		if !dec.Allow {
			_ = os.Remove(cl.inflightPath)
			if logOut != nil {
				fmt.Fprintf(logOut, "[clee-autopub] skip (%s score=%d src=%s): %s\n", dec.Reason, dec.Score, item.Source, item.Path)
			}
			continue
		}
		res, pubErr := PublishFile(ctx, cfg, item.Path, "", item.Origin)
		_ = os.Remove(cl.inflightPath)
		if pubErr != nil {
			if logOut != nil {
				fmt.Fprintf(logOut, "[clee-autopub] publish error (%v): %s\n", pubErr, item.Path)
			}
			// Re-queue for retry if still fresh (< 15 minutes since first queued)
			firstQueued := item.FirstQueuedMs
			if firstQueued == 0 {
				firstQueued = item.UpdatedAtMs
			}
			if nowMs-firstQueued < int64((15 * time.Minute).Milliseconds()) {
				item.FlushNow = false
				item.FirstQueuedMs = firstQueued
				item.UpdatedAtMs = time.Now().UnixMilli()
				_ = Enqueue(spoolDir, item)
				remaining++
			}
			continue
		}
		if logOut != nil {
			state := "published"
			if res.Unchanged {
				state = "unchanged"
			} else if res.Proposed {
				state = "proposed"
			}
			fmt.Fprintf(logOut, "[clee-autopub] %s %s (score=%d src=%s): %s\n", state, res.DocID, dec.Score, item.Source, item.Path)
		}
	}
	return processed, remaining
}

// RunOneShotFlush acquires flush.lock and drains the spool cleanly (used when clee-watch is not active).
func RunOneShotFlush(ctx context.Context, spoolDir string, cfg TransportConfig, debounce time.Duration, logOut io.Writer) error {
	if spoolDir == "" {
		spoolDir = DefaultSpoolDir()
	}
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return err
	}
	lockFile, err := os.OpenFile(filepath.Join(spoolDir, "flush.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := flockExclusive(lockFile, true); err != nil {
		return nil // another flusher is already running
	}
	defer flockUnlock(lockFile)

	// Wait long enough to cover debounce + up to 2 retry cycles without lingering indefinitely
	waitWindow := debounce + 15*time.Second
	if waitWindow < 20*time.Second {
		waitWindow = 20 * time.Second
	}
	deadline := time.Now().Add(waitWindow)
	for time.Now().Before(deadline) {
		_, rem := FlushSpool(ctx, spoolDir, cfg, debounce, logOut)
		if rem == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return nil
}
