package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseDurationAndBytes(t *testing.T) {
	d, err := ParseDuration("30d")
	if err != nil || d != 30*24*time.Hour {
		t.Fatalf("ParseDuration(30d) = %v, %v", d, err)
	}
	d, err = ParseDuration("12h")
	if err != nil || d != 12*time.Hour {
		t.Fatalf("ParseDuration(12h) = %v, %v", d, err)
	}

	b, err := ParseBytes("10GiB")
	if err != nil || b != 10*(1<<30) {
		t.Fatalf("ParseBytes(10GiB) = %d, %v", b, err)
	}
	b, err = ParseBytes("500M")
	if err != nil || b != 500*(1<<20) {
		t.Fatalf("ParseBytes(500M) = %d, %v", b, err)
	}
}

func TestParseMergeAndReplace(t *testing.T) {
	rawMerge := []byte(`
mode = "merge"

[[target]]
name = "custom-cache"
category = "ml"
path = "/tmp/custom-cache"
max_age = "14d"
max_size = "2GiB"

[[target]]
name = "go-build"
max_size = "4GiB"

[[check]]
name = "custom-env"
type = "env"
var = "MY_CACHE_LIMIT"
suggestion = "export MY_CACHE_LIMIT=1G"
`)
	res, err := Parse(rawMerge, "test.toml")
	if err != nil {
		t.Fatalf("merge parse failed: %v", err)
	}

	var foundCustom, foundGoBuild bool
	for _, tgt := range res.Targets {
		if tgt.Name == "custom-cache" && tgt.MaxBytes == 2*(1<<30) && tgt.Category == "ml" {
			foundCustom = true
		}
		if tgt.Name == "go-build" && tgt.MaxBytes == 4*(1<<30) {
			foundGoBuild = true
		}
	}
	if !foundCustom || !foundGoBuild {
		t.Fatalf("expected merged targets, got custom=%v go-build=%v", foundCustom, foundGoBuild)
	}

	var foundCheck bool
	for _, c := range res.Checks {
		if c.Name == "custom-env" && c.Var == "MY_CACHE_LIMIT" {
			foundCheck = true
		}
	}
	if !foundCheck {
		t.Fatalf("expected custom check in merged checks: %+v", res.Checks)
	}

	rawReplace := []byte(`
mode = "replace"

[[target]]
name = "only-one"
path = "/tmp/only-one"
max_size = "1GiB"
`)
	rep, err := Parse(rawReplace, "replace.toml")
	if err != nil {
		t.Fatalf("replace parse failed: %v", err)
	}
	if len(rep.Targets) != 1 || len(rep.Checks) != 0 {
		t.Fatalf("expected 1 target and 0 checks in replace mode, got %d/%d", len(rep.Targets), len(rep.Checks))
	}
}

func TestLoadMultipleFilesInConfigDir(t *testing.T) {
	dir := t.TempDir()
	mainCfg := filepath.Join(dir, "config.toml")
	extraA := filepath.Join(dir, "10-alpha.toml")
	extraB := filepath.Join(dir, "20-beta.toml")

	if err := os.WriteFile(mainCfg, []byte(`
[[target]]
name = "alpha"
path = "/tmp/alpha"
max_size = "1GiB"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraA, []byte(`
[[target]]
name = "alpha"
max_size = "2GiB"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraB, []byte(`
[[check]]
name = "beta-env"
type = "env"
var = "BETA_VAR"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	files, err := discoverConfigFiles(dir, "config.toml")
	if err != nil {
		t.Fatalf("discoverConfigFiles failed: %v", err)
	}
	res, err := LoadFiles(files)
	if err != nil {
		t.Fatalf("LoadFiles failed: %v", err)
	}

	var alphaSize int64
	for _, tgt := range res.Targets {
		if tgt.Name == "alpha" {
			alphaSize = tgt.MaxBytes
		}
	}
	if alphaSize != 2*(1<<30) {
		t.Fatalf("expected 10-alpha.toml to override config.toml to 2GiB, got %d", alphaSize)
	}

	var foundBeta bool
	for _, c := range res.Checks {
		if c.Name == "beta-env" {
			foundBeta = true
		}
	}
	if !foundBeta {
		t.Fatalf("expected beta-env check loaded from 20-beta.toml")
	}
}
