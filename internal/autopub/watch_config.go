package autopub

import (
	"io"
	"time"
)

// WatchConfig configures the zero-config pruned inotify fallback daemon + spool processor.
type WatchConfig struct {
	RootDir    string
	SpoolDir   string
	Transport  TransportConfig
	Debounce   time.Duration
	MaxWatches int
	MaxDepth   int
	LogOut     io.Writer
}
