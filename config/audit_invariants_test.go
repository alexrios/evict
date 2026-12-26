package config

import (
	"math"
	"math/rand/v2"
	"testing"
)

// Property I10: ParseDuration must reject negative, NaN, Inf, and overflowing durations.
func TestCounterexample_ParseDurationInvalidInputs(t *testing.T) {
	bad := []string{"NaNd", "Infd", "+Infd", "999999d", "-1h", "-24h"}
	for _, s := range bad {
		d, err := ParseDuration(s)
		if err == nil {
			t.Errorf("COUNTEREXAMPLE I10: ParseDuration(%q) accepted -> %v (int64=%d)", s, d, int64(d))
		}
	}
}

// Property I11: ParseBytes must reject negative, NaN, Inf, and overflowing byte sizes.
func TestCounterexample_ParseBytesInvalidInputs(t *testing.T) {
	bad := []string{"NaN", "NaNGiB", "Inf", "+InfGB", "10000000TiB", "1e30B"}
	for _, s := range bad {
		b, err := ParseBytes(s)
		if err == nil {
			t.Errorf("COUNTEREXAMPLE I11: ParseBytes(%q) accepted -> %d (isMinInt64=%v)", s, b, b == math.MinInt64)
		}
	}
}

// Property I12: Overriding a disabled check's message/suggestion without specifying `enabled`
// must preserve enabled=false (not silently re-enable it).
func TestCounterexample_MergeChecksReenablesDisabled(t *testing.T) {
	file1 := []byte(`
[[check]]
name = "docker"
type = "docker"
enabled = false
`)
	file2 := []byte(`
[[check]]
name = "docker"
suggestion = "custom hint"
`)
	res, err := Parse(file1, "1.toml")
	if err != nil {
		t.Fatal(err)
	}
	res, err = ParseInto(res, file2, "2.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Checks {
		if c.Name == "docker" && c.Enabled != nil && *c.Enabled {
			t.Errorf("COUNTEREXAMPLE I12: overriding suggestion on disabled check silently re-enabled it (Enabled=true)")
		}
	}
}

// Property I12b: Unknown TOML keys must be rejected (strict decode).
func TestCounterexample_UnknownTOMLKeySilentlyIgnored(t *testing.T) {
	raw := []byte(`
[[target]]
name = "typo-target"
path = "/tmp/typo"
max_bytes = "1GiB"
`)
	if _, err := Parse(raw, "typo.toml"); err == nil {
		t.Errorf("expected error for unknown TOML key `max_bytes`, got nil")
	}
}

// Regression LOW #1: mergeChecks must store trimmed check names so subsequent overrides match.
func TestRegression_MergeChecksTrimsName(t *testing.T) {
	f1 := []byte(`
[[check]]
name = "  my-check  "
type = "env"
var = "FOO"
`)
	f2 := []byte(`
[[check]]
name = "my-check"
suggestion = "set FOO"
`)
	res, err := Parse(f1, "1.toml")
	if err != nil {
		t.Fatal(err)
	}
	res, err = ParseInto(res, f2, "2.toml")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, c := range res.Checks {
		if c.Name == "my-check" {
			count++
			if c.Suggestion != "set FOO" {
				t.Fatalf("override did not match trimmed name: %+v", c)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected 1 merged check named my-check, got %d (%+v)", count, res.Checks)
	}
}

// Property I12d: Explicit prune_cmd = [] clears IsDirOnly and restores file-evicted mode.
func TestProperty_ClearPruneCmd(t *testing.T) {
	raw := []byte(`
[[target]]
name = "go-mod"
prune_cmd = []
`)
	res, err := Parse(raw, "clear.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tgt := range res.Targets {
		if tgt.Name == "go-mod" {
			if tgt.IsDirOnly || len(tgt.PruneCmd) != 0 {
				t.Fatalf("expected go-mod cleared to file-evicted, got IsDirOnly=%v PruneCmd=%v", tgt.IsDirOnly, tgt.PruneCmd)
			}
			return
		}
	}
	t.Fatal("go-mod target missing")
}

// Property I12c: Random valid merge sequences preserve unique target names and non-empty Dir.
func TestProperty_MergeTargetsUniqueAndNonEmptyDir(t *testing.T) {
	rng := rand.New(rand.NewPCG(99, 13))
	names := []string{"go-build", "alpha", "beta", "gamma", "delta"}

	for range 200 {
		base, err := Parse([]byte(`mode = "merge"`), "base.toml")
		if err != nil {
			t.Fatal(err)
		}
		var ov []TargetConfig
		for range rng.IntN(10) {
			name := names[rng.IntN(len(names))]
			ov = append(ov, TargetConfig{
				Name:     name,
				Path:     "/tmp/" + name,
				Disabled: rng.IntN(5) == 0,
			})
		}
		out, err := mergeTargets(base.Targets, ov)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		seen := make(map[string]bool, len(out))
		for _, tgt := range out {
			if seen[tgt.Name] {
				t.Fatalf("duplicate target name %q", tgt.Name)
			}
			seen[tgt.Name] = true
			if tgt.Dir == "" {
				t.Fatalf("empty Dir for target %q", tgt.Name)
			}
		}
	}
}
