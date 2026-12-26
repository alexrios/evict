// Package index maintains a persistent cache-size index and optional live daemon.
package index

import (
	"bufio"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexrios/evict/cache"
	"github.com/alexrios/evict/paths"
)

const CurrentVersion = 1

// Entry holds the cached total byte size for a single target directory.
type Entry struct {
	Dir        string    `json:"dir"`
	Exists     bool      `json:"exists"`
	TotalBytes int64     `json:"totalBytes"`
	UpdatedAt  time.Time `json:"updatedAt"`
	Source     string    `json:"source"` // "scan" or "daemon"
}

// Store is the on-disk and daemon-served cache index.
type Store struct {
	Version   int              `json:"version"`
	Degraded  bool             `json:"degraded,omitempty"`
	LastError string           `json:"lastError,omitempty"`
	Entries   map[string]Entry `json:"entries"`
}

// DaemonStats reports live status from a running evict daemon.
type DaemonStats struct {
	PID         int       `json:"pid"`
	WatchedDirs int       `json:"watchedDirs"`
	Targets     int       `json:"targets"`
	Rescans     int64     `json:"rescans"`
	Degraded    bool      `json:"degraded,omitempty"`
	LastError   string    `json:"lastError,omitempty"`
	LastUpdated time.Time `json:"lastUpdated"`
	IndexPath   string    `json:"indexPath"`
	SocketPath  string    `json:"socketPath"`
}

// DefaultIndexPath returns the OS-standard persistent index path (~/.cache/evict/index.json on Linux).
func DefaultIndexPath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return ""
		}
		dir = filepath.Join(home, ".cache")
	}
	return filepath.Join(dir, "evict", "index.json")
}

// DefaultSocketPath returns the Unix socket path for the evict daemon.
func DefaultSocketPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "evict", "evict.sock")
	}
	if p := DefaultIndexPath(); p != "" {
		return filepath.Join(filepath.Dir(p), "evict.sock")
	}
	return ""
}

// NewStore returns an initialized empty Store.
func NewStore() Store {
	return Store{
		Version: CurrentVersion,
		Entries: make(map[string]Entry),
	}
}

// Clone returns a deep copy of s.
func (s Store) Clone() Store {
	out := Store{
		Version:   s.Version,
		Degraded:  s.Degraded,
		LastError: s.LastError,
		Entries:   make(map[string]Entry, len(s.Entries)),
	}
	maps.Copy(out.Entries, s.Entries)
	return out
}

// Load reads index.json from path. A missing file returns an empty Store with nil error.
func Load(path string) (Store, error) {
	if path == "" {
		return NewStore(), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewStore(), nil
		}
		return Store{}, fmt.Errorf("read index %s: %w", path, err)
	}
	var s Store
	if err := json.Unmarshal(data, &s); err != nil {
		return NewStore(), fmt.Errorf("parse index %s: %w", path, err)
	}
	if s.Version != CurrentVersion || s.Entries == nil {
		return NewStore(), nil
	}
	return s, nil
}

// Save atomically writes s to path using a temp file + rename in the same directory.
func Save(path string, s Store) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	s.Version = CurrentVersion
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("marshal index: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".index-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp index: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write temp index: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp index: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename index: %w", err)
	}
	return nil
}

// UpdateFromScans returns a new Store with live scan results merged in.
// Failing targets are removed instead of retaining stale byte totals.
func (s Store) UpdateFromScans(targets []paths.Target, scans []cache.ScanResult, errs []error, source string, now time.Time) Store {
	out := s.Clone()
	out.Version = CurrentVersion
	for i, t := range targets {
		if errs[i] != nil {
			delete(out.Entries, t.Dir)
			continue
		}
		out.Entries[t.Dir] = Entry{
			Dir:        t.Dir,
			Exists:     scans[i].Exists,
			TotalBytes: scans[i].TotalBytes,
			UpdatedAt:  now,
			Source:     source,
		}
	}
	return out
}

// UpdateTarget refreshes a single target entry on disk (best effort, e.g. after evict run).
func UpdateTarget(indexPath, dir string, res cache.ScanResult, now time.Time) error {
	s, err := Load(indexPath)
	if err != nil {
		s = NewStore()
	}
	s.Entries[dir] = Entry{
		Dir:        dir,
		Exists:     res.Exists,
		TotalBytes: res.TotalBytes,
		UpdatedAt:  now,
		Source:     "scan",
	}
	return Save(indexPath, s)
}

// DeleteTarget invalidates a single target entry on disk (e.g. after native prune or partial error).
func DeleteTarget(indexPath, dir string) error {
	s, err := Load(indexPath)
	if err != nil {
		return nil
	}
	if _, ok := s.Entries[dir]; !ok {
		return nil
	}
	delete(s.Entries, dir)
	return Save(indexPath, s)
}

func daemonRequest(socketPath, cmd string) (string, error) {
	if socketPath == "" {
		return "", errors.New("empty socket path")
	}
	conn, err := net.DialTimeout("unix", socketPath, 150*time.Millisecond)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := conn.Write([]byte(cmd + "\n")); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// QueryDaemon fetches the live Store snapshot from a running evict daemon.
func QueryDaemon(socketPath string) (Store, error) {
	line, err := daemonRequest(socketPath, "STATUS")
	if err != nil {
		return Store{}, err
	}
	var s Store
	if err := json.Unmarshal([]byte(line), &s); err != nil {
		return Store{}, err
	}
	if s.Version != CurrentVersion || s.Entries == nil {
		return Store{}, errors.New("invalid daemon index payload")
	}
	return s, nil
}

// QueryDaemonStats fetches status metadata from a running evict daemon.
func QueryDaemonStats(socketPath string) (DaemonStats, error) {
	line, err := daemonRequest(socketPath, "STATS")
	if err != nil {
		return DaemonStats{}, err
	}
	var st DaemonStats
	if err := json.Unmarshal([]byte(line), &st); err != nil {
		return DaemonStats{}, err
	}
	return st, nil
}

// StopDaemon requests a running evict daemon to shut down gracefully and waits
// for its socket and lockfile to be released so immediate restarts do not race flock.
func StopDaemon(socketPath string) error {
	if _, err := daemonRequest(socketPath, "STOP"); err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, statErr := os.Stat(socketPath)
		if errors.Is(statErr, os.ErrNotExist) && daemonLockFree(socketPath+".lock") {
			return nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	return fmt.Errorf("daemon at %s did not stop within timeout", socketPath)
}

func resolveFromStore(s Store, targets []paths.Target) ([]cache.ScanResult, []error, bool) {
	results := make([]cache.ScanResult, len(targets))
	errs := make([]error, len(targets))
	for i, t := range targets {
		e, ok := s.Entries[t.Dir]
		if !ok {
			return nil, nil, false
		}
		results[i] = cache.ScanResult{
			Dir:        t.Dir,
			Exists:     e.Exists,
			TotalBytes: e.TotalBytes,
		}
	}
	return results, errs, true
}

// Lookup resolves target totals from a live, non-degraded daemon only.
// Static index.json snapshots are NOT served implicitly because they can become
// permanently stale when no daemon is running; use LookupFile explicitly for --cached.
func Lookup(socketPath string, targets []paths.Target) ([]cache.ScanResult, []error, bool) {
	ds, err := QueryDaemon(socketPath)
	if err != nil || ds.Degraded {
		return nil, nil, false
	}
	res, errs, ok := resolveFromStore(ds, targets)
	return res, errs, ok
}

// LookupFile resolves target totals from the static index.json file (opt-in --cached mode).
func LookupFile(indexPath string, targets []paths.Target) ([]cache.ScanResult, []error, bool) {
	fs, err := Load(indexPath)
	if err != nil || len(fs.Entries) == 0 {
		return nil, nil, false
	}
	return resolveFromStore(fs, targets)
}
