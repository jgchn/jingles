package config

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"
)

// PollInterval is how often Watch reads the file. The kubelet updates a mounted
// ConfigMap by swapping a symlink in its directory, which file-change
// notifications on the file itself miss; reading a small file every few seconds
// sees every swap.
const PollInterval = 3 * time.Second

// Watcher reloads config.yaml when its content changes.
type Watcher struct {
	path string
	sum  [32]byte // of the content last loaded or rejected
}

// NewWatcher loads path once. It fails if the first load fails: with no good
// config there is nothing to keep running on.
func NewWatcher(path string) (*Watcher, *Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := Parse(b)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Watcher{path: path, sum: sha256.Sum256(b)}, cfg, nil
}

// Run polls every interval until ctx ends. On new content that validates it calls
// onChange; on new content that does not, it calls onError once, and the caller
// keeps its last good config. A file that cannot be read (mid-swap, say) is
// retried quietly on the next poll.
func (w *Watcher) Run(ctx context.Context, interval time.Duration, onChange func(*Config), onError func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Check(onChange, onError)
		}
	}
}

// Check is one poll of Run.
func (w *Watcher) Check(onChange func(*Config), onError func(error)) {
	b, err := os.ReadFile(w.path)
	if err != nil {
		return
	}
	sum := sha256.Sum256(b)
	if sum == w.sum {
		return
	}
	w.sum = sum
	cfg, err := Parse(b)
	if err != nil {
		onError(fmt.Errorf("%s: %w; keeping the last good config", w.path, err))
		return
	}
	onChange(cfg)
}
