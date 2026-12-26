//go:build !linux

package index

import (
	"context"
	"errors"

	"github.com/alexrios/evict/paths"
)

// RunDaemon is currently implemented on Linux only (uses inotify).
func RunDaemon(_ context.Context, _ []paths.Target, _, _ string) error {
	return errors.New("evict daemon is currently supported on Linux only")
}

func daemonLockFree(_ string) bool { return true }
