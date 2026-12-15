//go:build linux

package autopub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

type burstBucket struct {
	mdPaths      map[string]time.Time
	allPaths     map[string]time.Time
	trippedUntil time.Time
	lastSeen     time.Time
}

type pendingWatch struct {
	path      string
	bucketKey string
	updatedAt time.Time
}

type publishedSig struct {
	mtime      int64
	size       int64
	recordedAt time.Time
}

type watchEvent struct {
	dir  string
	name string
	mask uint32
}

// RunWatch runs the pruned Linux inotify watcher + 3s burst circuit-breaker + hook spool flusher.
// It acquires watch.lock in SpoolDir so `clee hook` skips spawning one-shot flushers while live.
func RunWatch(ctx context.Context, wcfg WatchConfig) error {
	if wcfg.RootDir == "" {
		home, _ := os.UserHomeDir()
		if home == "" {
			return fmt.Errorf("unable to determine home directory")
		}
		wcfg.RootDir = home
	}
	rootAbs, err := filepath.Abs(wcfg.RootDir)
	if err != nil {
		return err
	}
	if wcfg.SpoolDir == "" {
		wcfg.SpoolDir = DefaultSpoolDir()
	}
	if wcfg.Debounce <= 0 {
		wcfg.Debounce = 5 * time.Second
	}
	if wcfg.MaxWatches <= 0 {
		wcfg.MaxWatches = 36864
	}
	if wcfg.MaxDepth <= 0 {
		wcfg.MaxDepth = 6
	}
	// Reserve headroom strictly for brand-new runtime directories created after startup
	// so initial boot walk NEVER starves `mkdir && write` on dense hosts!
	bootMaxWatches := wcfg.MaxWatches
	if bootMaxWatches > 4096 {
		bootMaxWatches -= 4096
	}
	if wcfg.LogOut == nil {
		wcfg.LogOut = os.Stderr
	}

	if err := os.MkdirAll(wcfg.SpoolDir, 0o700); err != nil {
		return err
	}
	lockFile, err := os.OpenFile(filepath.Join(wcfg.SpoolDir, "watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := flockExclusive(lockFile, true); err != nil {
		return fmt.Errorf("another clee watch instance is already running")
	}
	defer flockUnlock(lockFile)

	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("inotify_init1: %w", err)
	}
	defer syscall.Close(fd)

	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return fmt.Errorf("epoll_create1: %w", err)
	}
	defer syscall.Close(epfd)
	if err := syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{
		Events: syscall.EPOLLIN,
		Fd:     int32(fd),
	}); err != nil {
		return fmt.Errorf("epoll_ctl: %w", err)
	}

	excludes := DefaultExcludeDirs()
	wdToDir := map[int]string{}
	dirToWd := map[string]int{}
	var watchMu sync.Mutex
	var capWarnOnce sync.Once
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		logMu.Lock()
		fmt.Fprintf(wcfg.LogOut, format, args...)
		logMu.Unlock()
	}

	const watchMask = syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_TO | syscall.IN_CREATE | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF

	addWatchDir := func(dir string, limit int) bool {
		clean := filepath.Clean(dir)
		for _, ex := range excludes {
			if ex != "" && isUnderDir(clean, filepath.Clean(ex)) {
				return false
			}
		}
		watchMu.Lock()
		defer watchMu.Unlock()
		if _, exists := dirToWd[clean]; exists {
			return false
		}
		if len(dirToWd) >= limit {
			capWarnOnce.Do(func() {
				logf("[clee-watch] WARN: reached watch limit=%d (max=%d); older/deeper dirs will rely on clee hook\n", limit, wcfg.MaxWatches)
			})
			return false
		}
		wd, werr := syscall.InotifyAddWatch(fd, clean, watchMask)
		if werr != nil {
			if errors.Is(werr, syscall.ENOSPC) {
				capWarnOnce.Do(func() {
					logf("[clee-watch] WARN: kernel inotify watch limit hit (ENOSPC at %d watches)\n", len(dirToWd))
				})
			}
			return false
		}
		if prevDir, existed := wdToDir[wd]; existed && prevDir != clean {
			delete(dirToWd, prevDir)
		}
		wdToDir[wd] = clean
		dirToWd[clean] = wd
		return true
	}

	removeSubtreeWatches := func(oldPrefix string) {
		cleanPrefix := filepath.Clean(oldPrefix)
		var toRm []int
		watchMu.Lock()
		for dir, wd := range dirToWd {
			if dir == cleanPrefix || isUnderDir(dir, cleanPrefix) {
				toRm = append(toRm, wd)
				delete(dirToWd, dir)
				delete(wdToDir, wd)
			}
		}
		watchMu.Unlock()
		for _, wd := range toRm {
			_, _ = syscall.InotifyRmWatch(fd, uint32(wd))
		}
	}

	var stateMu sync.Mutex
	buckets := map[string]*burstBucket{}
	globalBucket := &burstBucket{}
	pending := map[string]pendingWatch{}
	published := map[string]publishedSig{}

	bucketKeyFor := func(filePath string) string {
		if g := findGitRoot(filePath); g != "" {
			return g
		}
		return filepath.Dir(filePath)
	}

	prunePathMap := func(m map[string]time.Time, cutoff time.Time) {
		for k, t := range m {
			if !t.After(cutoff) {
				delete(m, k)
			}
		}
	}

	// recordBurstLocked updates both per-bucket and global 3s sliding windows,
	// deduplicated by distinct file path (P2-1) so repeated appends to ONE report never trip the breaker.
	// Trips cooldown if:
	// - same repo's .git/HEAD or FETCH_HEAD changed within 5s (supports worktree .git files!)
	// - >= 4 DISTINCT .md files written in same bucket within 3s
	// - >= 6 DISTINCT arbitrary files written in same bucket within 3s (blocks scp/rsync/tar bursts!)
	// - >= 10 DISTINCT .md files written globally across all watched dirs within 3s
	recordBurstLocked := func(bkey, fullPath string, isMD bool, now time.Time) (trippedBucket bool, trippedGlobal bool) {
		cutoff := now.Add(-3 * time.Second)
		b := buckets[bkey]
		if b == nil {
			b = &burstBucket{
				mdPaths:  map[string]time.Time{},
				allPaths: map[string]time.Time{},
			}
			buckets[bkey] = b
		}
		if globalBucket.mdPaths == nil {
			globalBucket.mdPaths = map[string]time.Time{}
		}
		b.lastSeen = now
		prunePathMap(b.allPaths, cutoff)
		b.allPaths[fullPath] = now
		if isMD {
			prunePathMap(b.mdPaths, cutoff)
			b.mdPaths[fullPath] = now
			prunePathMap(globalBucket.mdPaths, cutoff)
			globalBucket.mdPaths[fullPath] = now
			globalBucket.lastSeen = now
		}

		// Check git HEAD / FETCH_HEAD switch within last 5s (supports standard .git/ dir & worktree .git file)
		if bkey != "" {
			if gitDir := ResolveGitDir(bkey); gitDir != "" {
				for _, gf := range []string{"HEAD", "FETCH_HEAD"} {
					if fi, err := os.Stat(filepath.Join(gitDir, gf)); err == nil && now.Sub(fi.ModTime()) <= 5*time.Second {
						b.trippedUntil = now.Add(10 * time.Second)
						trippedBucket = true
					}
				}
			}
		}
		if len(b.mdPaths) >= 4 || len(b.allPaths) >= 6 {
			b.trippedUntil = now.Add(10 * time.Second)
			trippedBucket = true
		}
		if now.Before(b.trippedUntil) {
			trippedBucket = true
		}
		if len(globalBucket.mdPaths) >= 10 {
			globalBucket.trippedUntil = now.Add(10 * time.Second)
			trippedGlobal = true
		}
		if now.Before(globalBucket.trippedUntil) {
			trippedGlobal = true
		}
		return trippedBucket, trippedGlobal
	}

	handleFileActivity := func(fullPath string, isMD bool, now time.Time) {
		bkey := bucketKeyFor(fullPath)
		stateMu.Lock()
		trippedBucket, trippedGlobal := recordBurstLocked(bkey, fullPath, isMD, now)
		if trippedGlobal {
			clear(pending)
			stateMu.Unlock()
			return
		}
		if trippedBucket {
			for k, p := range pending {
				if p.bucketKey == bkey {
					delete(pending, k)
				}
			}
			stateMu.Unlock()
			return
		}
		if isMD {
			pending[fullPath] = pendingWatch{
				path:      fullPath,
				bucketKey: bkey,
				updatedAt: now,
			}
		}
		stateMu.Unlock()
	}

	walkAndWatch := func(startDir string, startDepth int, scanFreshFiles bool, watchLimit int) {
		type bfsItem struct {
			dir   string
			depth int
		}
		queue := []bfsItem{{dir: startDir, depth: startDepth}}
		now := time.Now()
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]

			// Skip Python virtualenvs even if named oddly
			if cur.dir != rootAbs {
				if _, err := os.Stat(filepath.Join(cur.dir, "pyvenv.cfg")); err == nil {
					continue
				}
			}
			watchMu.Lock()
			atCap := len(dirToWd) >= watchLimit
			watchMu.Unlock()
			if !atCap {
				addWatchDir(cur.dir, watchLimit)
			}
			entries, err := os.ReadDir(cur.dir)
			if err != nil {
				continue
			}

			// Always scan fresh files in newly created runtime subdirs even if watch cap is reached
			if scanFreshFiles {
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					fi, ierr := e.Info()
					if ierr != nil || !fi.Mode().IsRegular() {
						continue
					}
					if now.Sub(fi.ModTime()) <= 10*time.Second {
						full := filepath.Join(cur.dir, e.Name())
						handleFileActivity(full, strings.EqualFold(filepath.Ext(e.Name()), ".md"), now)
					}
				}
			}
			if atCap {
				if !scanFreshFiles {
					return
				}
				continue
			}

			if cur.depth >= wcfg.MaxDepth {
				continue
			}
			type childDir struct {
				path    string
				modTime int64
			}
			var children []childDir
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				if IsPrunedDirName(e.Name()) {
					continue
				}
				childPath := filepath.Join(cur.dir, e.Name())
				excluded := false
				for _, ex := range excludes {
					if ex != "" && isUnderDir(childPath, filepath.Clean(ex)) {
						excluded = true
						break
					}
				}
				if excluded {
					continue
				}
				var mt int64
				if fi, ierr := e.Info(); ierr == nil {
					mt = fi.ModTime().UnixNano()
				}
				children = append(children, childDir{path: childPath, modTime: mt})
			}
			sort.Slice(children, func(i, j int) bool {
				return children[i].modTime > children[j].modTime
			})
			for _, ch := range children {
				queue = append(queue, bfsItem{dir: ch.path, depth: cur.depth + 1})
			}
		}
	}

	dirDepth := func(p string) int {
		rel, err := filepath.Rel(rootAbs, p)
		if err != nil || rel == "." {
			return 0
		}
		return strings.Count(filepath.ToSlash(rel), "/") + 1
	}

	walkAndWatch(rootAbs, 0, false, bootMaxWatches)
	watchMu.Lock()
	initialCount := len(dirToWd)
	watchMu.Unlock()
	logf("[clee-watch] started root=%s host=%s watched_dirs=%d spool=%s\n", rootAbs, wcfg.Transport.Host, initialCount, wcfg.SpoolDir)

	eventCh := make(chan watchEvent, 2048)

	// 1. Epoll-driven inotify reader goroutine (zero 150ms sleep blind window!)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 64*1024)
		epEvents := make([]syscall.EpollEvent, 8)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			nReady, eerr := syscall.EpollWait(epfd, epEvents, 250)
			if eerr != nil {
				if errors.Is(eerr, syscall.EINTR) {
					continue
				}
				return
			}
			if nReady == 0 {
				continue
			}
			for {
				n, rerr := syscall.Read(fd, buf)
				if rerr != nil {
					if errors.Is(rerr, syscall.EAGAIN) || errors.Is(rerr, syscall.EWOULDBLOCK) {
						break
					}
					if errors.Is(rerr, syscall.EINTR) {
						continue
					}
					return
				}
				offset := 0
				for offset+syscall.SizeofInotifyEvent <= n {
					raw := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[offset]))
					offset += syscall.SizeofInotifyEvent
					nameLen := int(raw.Len)
					if offset+nameLen > n {
						break
					}
					nameBytes := buf[offset : offset+nameLen]
					offset += nameLen
					name := strings.TrimRight(string(nameBytes), "\x00")
					wd := int(raw.Wd)

					watchMu.Lock()
					dir := wdToDir[wd]
					if raw.Mask&syscall.IN_IGNORED != 0 {
						// Kernel confirmed watch removal — clean up ONLY if dir still maps to this wd
						delete(wdToDir, wd)
						if dir != "" && dirToWd[dir] == wd {
							delete(dirToWd, dir)
						}
					}
					watchMu.Unlock()

					if dir == "" {
						continue
					}
					// Self-move / self-delete events have empty `name`; forward them so main loop
					// can safely drop stale moved subtrees without clobbering a re-bound watch!
					if name == "" && raw.Mask&(syscall.IN_MOVE_SELF|syscall.IN_DELETE_SELF) == 0 {
						continue
					}
					select {
					case eventCh <- watchEvent{dir: dir, name: name, mask: raw.Mask}:
					case <-ctx.Done():
						return
					default:
					}
				}
			}
		}
	}()

	// 2. Dedicated background publish worker goroutine (NEVER blocks inotify event draining!)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		tickCount := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tickCount++
				// Drain hook spool first (higher signal!)
				FlushSpool(ctx, wcfg.SpoolDir, wcfg.Transport, wcfg.Debounce, &lockedWriter{mu: &logMu, w: wcfg.LogOut})

				// Snapshot ready inotify watch candidates
				now := time.Now()
				var ready []pendingWatch
				stateMu.Lock()
				globalTripped := now.Before(globalBucket.trippedUntil)
				for k, p := range pending {
					if globalTripped {
						delete(pending, k)
						continue
					}
					if b := buckets[p.bucketKey]; b != nil && now.Before(b.trippedUntil) {
						delete(pending, k)
						continue
					}
					if now.Sub(p.updatedAt) >= wcfg.Debounce {
						ready = append(ready, p)
						delete(pending, k)
					}
				}
				// Periodic memory bounding (Nit-1)
				if tickCount%60 == 0 {
					for bk, b := range buckets {
						if now.Sub(b.lastSeen) > 2*time.Minute && !now.Before(b.trippedUntil) {
							delete(buckets, bk)
						}
					}
					if len(published) > 4096 {
						for pk, sig := range published {
							if now.Sub(sig.recordedAt) > 24*time.Hour {
								delete(published, pk)
							}
						}
						if len(published) > 4096 {
							clear(published)
						}
					}
				}
				stateMu.Unlock()

				for _, item := range ready {
					if ctx.Err() != nil {
						return
					}
					fi, err := os.Stat(item.path)
					if err != nil || !fi.Mode().IsRegular() {
						continue
					}
					sig := publishedSig{mtime: fi.ModTime().UnixNano(), size: fi.Size(), recordedAt: now}
					stateMu.Lock()
					prev, seen := published[item.path]
					stateMu.Unlock()
					if seen && prev.mtime == sig.mtime && prev.size == sig.size {
						continue
					}
					dec := Evaluate(item.path, FilterOptions{
						Source:   SourceWatch,
						CheckGit: true,
					})
					if !dec.Allow {
						continue
					}
					origin := "agent:watch@" + wcfg.Transport.Host
					res, pubErr := PublishFile(ctx, wcfg.Transport, item.path, "", origin)
					if pubErr != nil {
						logf("[clee-watch] publish error (%v), enqueuing for spool retry: %s\n", pubErr, item.path)
						// P2-2: Reuse spool's 15-minute retry queue on transient remote/network failure
						_ = Enqueue(wcfg.SpoolDir, SpoolItem{
							Path:   item.path,
							Origin: origin,
							Source: SourceWatch,
						})
						continue
					}
					stateMu.Lock()
					published[item.path] = sig
					stateMu.Unlock()
					state := "published"
					if res.Unchanged {
						state = "unchanged"
					} else if res.Proposed {
						state = "proposed"
					}
					logf("[clee-watch] %s %s (score=%d): %s\n", state, res.DocID, dec.Score, item.path)
				}
			}
		}
	}()

	// 3. Fast non-blocking event dispatch loop (never does HTTP or git exec)
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil

		case ev := <-eventCh:
			if ev.name == "" && ev.mask&(syscall.IN_MOVE_SELF|syscall.IN_DELETE_SELF) != 0 {
				// Only drop the watch subtree if the recorded path is actually gone from disk
				// (so a renamed directory already re-bound via IN_MOVED_TO is NEVER accidentally destroyed!)
				if _, statErr := os.Stat(ev.dir); os.IsNotExist(statErr) {
					removeSubtreeWatches(ev.dir)
				}
				continue
			}

			fullPath := filepath.Join(ev.dir, ev.name)
			if ev.mask&syscall.IN_ISDIR != 0 {
				if ev.mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 && !IsPrunedDirName(ev.name) {
					d := dirDepth(fullPath)
					if d <= wcfg.MaxDepth {
						walkAndWatch(fullPath, d, true, wcfg.MaxWatches)
					}
				}
				continue
			}

			if ev.mask&(syscall.IN_CLOSE_WRITE|syscall.IN_MOVED_TO) == 0 {
				continue
			}
			isMD := strings.EqualFold(filepath.Ext(ev.name), ".md")
			handleFileActivity(fullPath, isMD, time.Now())
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  interface{ Write([]byte) (int, error) }
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}
