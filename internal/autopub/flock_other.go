//go:build !unix

package autopub

import (
	"os"
	"os/exec"
)

func flockExclusive(f *os.File, nonBlocking bool) error {
	return nil
}

func flockUnlock(f *os.File) {}

func detachCommand(cmd *exec.Cmd) {}
