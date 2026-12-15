//go:build !linux

package autopub

import (
	"context"
	"errors"
)

// RunWatch is only supported on Linux (inotify). Non-Linux hosts should use `clee hook` + `clee flush`.
func RunWatch(ctx context.Context, wcfg WatchConfig) error {
	return errors.New("clee watch requires Linux inotify; use clee hook + clee flush on this OS")
}
