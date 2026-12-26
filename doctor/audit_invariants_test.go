package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

// Property I15: Journald limits set to 0 or garbage must not report OK.
func TestCounterexample_JournaldZeroOrInvalidLimit(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "journald.conf")
	dropIn := filepath.Join(dir, "journald.conf.d")
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, []byte("[Journal]\nSystemMaxUse=0\nMaxRetentionSec=not-a-duration\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := InspectJournald(conf, dropIn)
	if got.Status == StatusOK {
		t.Errorf("COUNTEREXAMPLE I15: InspectJournald reported OK for SystemMaxUse=0, MaxRetentionSec=not-a-duration: %+v", got)
	}
}

// Property I16: Docker BuildKit defaultKeepStorage set to 0 or garbage must not report OK.
func TestCounterexample_DockerInvalidKeepStorage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "daemon.json")
	if err := os.WriteFile(p, []byte(`{"builder":{"gc":{"enabled":true,"defaultKeepStorage":"not-a-size"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got := InspectDockerConfig(p)
	if got.Status == StatusOK {
		t.Errorf("COUNTEREXAMPLE I16: InspectDockerConfig reported OK for defaultKeepStorage=%q: %+v", "not-a-size", got)
	}
}

// Property I18: FormatBytes must handle >= 1 TiB cleanly and preserve unit labels consistent with ParseBytes.
func TestProperty_FormatBytesBasic(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1 << 20, "1.0 MiB"},
		{1 << 30, "1.0 GiB"},
		{1 << 40, "1.0 TiB"},
		{5 * (1 << 40), "5.0 TiB"},
	}
	for _, tc := range cases {
		if got := FormatBytes(tc.in); got != tc.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Regression #14: Compound systemd.time(7) values must be accepted.
func TestRegression_JournaldCompoundRetention(t *testing.T) {
	valid := []string{"14day", "1month 2weeks", "2w 3d", "1day 12h", "3600", "2 weeks"}
	for _, v := range valid {
		if !isValidJournaldRetention(v) {
			t.Errorf("expected valid retention %q", v)
		}
	}
	invalid := []string{"", "0", "0d 0h", "1day garbage", "-5d", "not-a-duration"}
	for _, v := range invalid {
		if isValidJournaldRetention(v) {
			t.Errorf("expected invalid retention %q", v)
		}
	}
}
