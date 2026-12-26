// Package paths resolves default cache directories across Linux and macOS.
package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Target describes a single cache directory managed by evict.
type Target struct {
	Name      string
	Category  string
	Dir       string
	MaxAge    time.Duration
	MaxBytes  int64
	PruneCmd  []string // optional native prune command (e.g. uv cache prune)
	Note      string
	IsDirOnly bool // true if Dir is inspected/reported but not file-evicted directly
}

const (
	GiB = int64(1 << 30)
	day = 24 * time.Hour
)

// DefaultTargets returns the standard developer cache targets for the current OS.
func DefaultTargets() []Target {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil && home != "" {
		cacheRoot = filepath.Join(home, ".cache")
	}

	var targets []Target
	add := func(t Target) {
		if t.Dir == "" {
			return
		}
		targets = append(targets, t)
	}

	if env := os.Getenv("GOCACHE"); env != "" {
		add(Target{Name: "go-build", Dir: env, MaxAge: 30 * day, MaxBytes: 10 * GiB})
	} else if cacheRoot != "" {
		add(Target{Name: "go-build", Dir: filepath.Join(cacheRoot, "go-build"), MaxAge: 30 * day, MaxBytes: 10 * GiB})
	}

	if env := os.Getenv("GOMODCACHE"); env != "" {
		add(Target{Name: "go-mod", Dir: env, MaxAge: 60 * day, MaxBytes: 10 * GiB, PruneCmd: []string{"go", "clean", "-modcache"}, IsDirOnly: true, Note: "safe to re-download"})
	} else if home != "" {
		goPath := os.Getenv("GOPATH")
		if goPath == "" {
			goPath = filepath.Join(home, "go")
		}
		add(Target{Name: "go-mod", Dir: filepath.Join(goPath, "pkg", "mod"), MaxAge: 60 * day, MaxBytes: 10 * GiB, PruneCmd: []string{"go", "clean", "-modcache"}, IsDirOnly: true, Note: "safe to re-download"})
	}

	if env := os.Getenv("ZIG_GLOBAL_CACHE_DIR"); env != "" {
		add(Target{Name: "zig", Dir: env, MaxAge: 30 * day, MaxBytes: 5 * GiB})
	} else if dir := xdgCacheDir(home, cacheRoot, "zig"); dir != "" {
		add(Target{Name: "zig", Dir: dir, MaxAge: 30 * day, MaxBytes: 5 * GiB})
	}

	if env := os.Getenv("UV_CACHE_DIR"); env != "" {
		add(Target{Name: "uv", Dir: env, MaxAge: 30 * day, MaxBytes: 10 * GiB, PruneCmd: []string{"uv", "cache", "prune"}, IsDirOnly: true})
	} else if dir := xdgCacheDir(home, cacheRoot, "uv"); dir != "" {
		add(Target{Name: "uv", Dir: dir, MaxAge: 30 * day, MaxBytes: 10 * GiB, PruneCmd: []string{"uv", "cache", "prune"}, IsDirOnly: true})
	}

	if cacheRoot != "" {
		add(Target{Name: "mise", Dir: filepath.Join(cacheRoot, "mise"), MaxAge: 30 * day, MaxBytes: 4 * GiB})
	}

	if home != "" {
		pnpmStore := pnpmStoreDir(home)
		add(Target{Name: "pnpm", Dir: pnpmStore, MaxAge: 30 * day, MaxBytes: 5 * GiB, PruneCmd: []string{"pnpm", "store", "prune"}, IsDirOnly: true})
		add(Target{Name: "npm", Dir: filepath.Join(home, ".npm"), MaxAge: 30 * day, MaxBytes: 3 * GiB})
	}

	return targets
}

// xdgCacheDir resolves tools (like uv and zig) that follow XDG_CACHE_HOME / ~/.cache
// on both Linux and macOS rather than ~/Library/Caches.
func xdgCacheDir(home, cacheRoot, name string) string {
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		return filepath.Join(xdg, name)
	}
	if home != "" {
		return filepath.Join(home, ".cache", name)
	}
	if cacheRoot != "" {
		return filepath.Join(cacheRoot, name)
	}
	return ""
}

func pnpmStoreDir(home string) string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "pnpm", "store")
	default:
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			return filepath.Join(xdg, "pnpm", "store")
		}
		legacy := filepath.Join(home, ".pnpm-store")
		if _, err := os.Stat(legacy); err == nil {
			return legacy
		}
		return filepath.Join(home, ".local", "share", "pnpm", "store")
	}
}
