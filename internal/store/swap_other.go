//go:build !linux

package store

import (
	"fmt"
	"os"
)

func atomicSwapDir(stageDir, cleanDest string) error {
	var oldBackup string
	if _, err := os.Stat(cleanDest); err == nil {
		oldBackup = cleanDest + ".prev-" + NewULID()
		if err := os.Rename(cleanDest, oldBackup); err != nil {
			return fmt.Errorf("backup swap (preserve old): %w", err)
		}
	}
	if err := os.Rename(stageDir, cleanDest); err != nil {
		if oldBackup != "" {
			_ = os.Rename(oldBackup, cleanDest)
		}
		return fmt.Errorf("backup swap (activate new): %w", err)
	}
	if oldBackup != "" {
		_ = os.RemoveAll(oldBackup)
	}
	return nil
}
