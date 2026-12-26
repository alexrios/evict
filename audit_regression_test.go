package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression test for commit 85d4ae2 (the ONLY bugfix commit in git history):
// Homebrew deprecated postflight `install:` blocks and `system_command` in favor of `install_steps:` with `run`.
func TestRegression_GoreleaserCaskInstallSteps(t *testing.T) {
	data, err := os.ReadFile(".goreleaser.yaml")
	if err != nil {
		t.Fatalf("read .goreleaser.yaml: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "install_steps:") {
		t.Errorf("expected .goreleaser.yaml to use install_steps: (fix 85d4ae2)")
	}
	if strings.Contains(content, "system_command") {
		t.Errorf("deprecated system_command found in .goreleaser.yaml (regresses fix 85d4ae2)")
	}
}

func captureStdout(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := fn()
	_ = w.Close()
	os.Stdout = origStdout
	buf := make([]byte, 16384)
	n, _ := r.Read(buf)
	_ = r.Close()
	return code, string(buf[:n])
}

// Counterexample I19: cmdRun --json must include error items when out.Exists == false.
func TestCounterexample_CmdRunJSONDropsStatError(t *testing.T) {
	dir := t.TempDir()
	notADir := filepath.Join(dir, "regular-file")
	if err := os.WriteFile(notADir, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfg, []byte(`
mode = "replace"
[[target]]
name = "broken"
path = "`+notADir+`"
max_size = "1MiB"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := captureStdout(t, func() int {
		return cmdRun([]string{"--json", "--config", cfg})
	})
	if code == 1 && !strings.Contains(out, "not a directory") {
		t.Errorf("cmdRun --json exited %d but dropped error from JSON output: %s", code, strings.TrimSpace(out))
	}
}

// Regression LOW #2: negative --max-age must exit with code 2.
func TestRegression_CmdRunNegativeMaxAge(t *testing.T) {
	code := cmdRun([]string{"--max-age", "-1h"})
	if code != 2 {
		t.Fatalf("expected exit 2 for negative --max-age, got %d", code)
	}
}

// Regression #4: evict run must not execute `go clean -modcache` when go-mod is under MaxBytes.
func TestRegression_CmdRunSkipsUnderCapGoMod(t *testing.T) {
	dir := t.TempDir()
	modDir := filepath.Join(dir, "mod")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "x.txt"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfg, []byte(`
mode = "replace"
[[target]]
name = "go-mod"
path = "`+modDir+`"
max_size = "10GiB"
prune_cmd = ["go", "clean", "-modcache"]
`), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := captureStdout(t, func() int {
		return cmdRun([]string{"--dry-run", "--json", "--config", cfg})
	})
	if code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if strings.Contains(out, "go clean -modcache") {
		t.Fatalf("expected under-cap go-mod to skip go clean -modcache, got: %s", out)
	}
}

// Regression #1: without a running daemon, cmdStatus must reflect disk mutations
// immediately instead of returning a permanently stale index.json snapshot.
func TestRegression_StatusReflectsDiskWithoutDaemon(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "rt"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))

	cacheDir := filepath.Join(tmp, "mycache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "a.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfg, []byte(`
mode = "replace"
[[target]]
name = "mycache"
path = "`+cacheDir+`"
max_size = "1MiB"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	_, out1 := captureStdout(t, func() int {
		return cmdStatus([]string{"--json", "--config", cfg})
	})
	if !strings.Contains(out1, `"bytes":100`) {
		t.Fatalf("expected 100 bytes on first status, got %s", out1)
	}

	// Mutate disk without running --fresh.
	if err := os.WriteFile(filepath.Join(cacheDir, "b.bin"), make([]byte, 250), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out2 := captureStdout(t, func() int {
		return cmdStatus([]string{"--json", "--config", cfg})
	})
	if !strings.Contains(out2, `"bytes":350`) {
		t.Fatalf("expected 350 bytes on second status (no stale index), got %s", out2)
	}
}

// Regression: `evict daemon --config foo.toml bogus` must exit 2 instead of silently launching daemon.
func TestRegression_CmdDaemonRejectsUnexpectedArg(t *testing.T) {
	if code := cmdDaemon([]string{"--config", "/dev/null", "bogus"}); code != 2 {
		t.Fatalf("expected exit 2 for unexpected daemon subcommand after flag, got %d", code)
	}
}
