package paths

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestDefaultTargetsAndXDGCache(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg-cache")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", xdg)
	t.Setenv("UV_CACHE_DIR", "")
	t.Setenv("ZIG_GLOBAL_CACHE_DIR", "")

	targets := DefaultTargets()
	byName := make(map[string]Target, len(targets))
	for _, tgt := range targets {
		byName[tgt.Name] = tgt
	}

	if got := byName["uv"].Dir; got != filepath.Join(xdg, "uv") {
		t.Errorf("uv.Dir = %q, want %q", got, filepath.Join(xdg, "uv"))
	}
	if got := byName["zig"].Dir; got != filepath.Join(xdg, "zig") {
		t.Errorf("zig.Dir = %q, want %q", got, filepath.Join(xdg, "zig"))
	}
	goMod := byName["go-mod"]
	if !goMod.IsDirOnly || !slices.Equal(goMod.PruneCmd, []string{"go", "clean", "-modcache"}) {
		t.Errorf("go-mod expected IsDirOnly + go clean -modcache, got %+v", goMod)
	}
}
