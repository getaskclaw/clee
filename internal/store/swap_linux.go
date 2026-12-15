//go:build linux

package store

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// atomicSwapDir atomically replaces cleanDest with stageDir.
// When cleanDest already exists on Linux, it uses a single kernel-atomic
// renameat2(RENAME_EXCHANGE) syscall so even a SIGKILL at any instruction
// NEVER leaves cleanDest missing or half-written.
func atomicSwapDir(stageDir, cleanDest string) error {
	if _, err := os.Stat(cleanDest); err == nil {
		if err := unix.Renameat2(unix.AT_FDCWD, stageDir, unix.AT_FDCWD, cleanDest, unix.RENAME_EXCHANGE); err != nil {
			return fmt.Errorf("backup atomic exchange: %w", err)
		}
		// stageDir now points to the previous backup directory; remove it cleanly.
		_ = os.RemoveAll(stageDir)
		return nil
	}
	if err := os.Rename(stageDir, cleanDest); err != nil {
		return fmt.Errorf("backup activate: %w", err)
	}
	return nil
}
