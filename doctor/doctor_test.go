package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInspectJournald(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "journald.conf")
	dropInDir := filepath.Join(dir, "journald.conf.d")
	if err := os.MkdirAll(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(conf, []byte("[Journal]\n#SystemMaxUse=1G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := InspectJournald(conf, dropInDir)
	if got.Status != StatusWarn {
		t.Fatalf("expected WARN when limits missing, got %+v", got)
	}

	dropIn := filepath.Join(dropInDir, "10-limits.conf")
	if err := os.WriteFile(dropIn, []byte("[Journal]\nSystemMaxUse=500M\nMaxRetentionSec=14day\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = InspectJournald(conf, dropInDir)
	if got.Status != StatusOK {
		t.Fatalf("expected OK when both limits set in drop-in, got %+v", got)
	}
}

func TestInspectDockerConfig(t *testing.T) {
	dir := t.TempDir()

	missing := InspectDockerConfig(filepath.Join(dir, "missing.json"))
	if missing.Status != StatusWarn {
		t.Fatalf("expected WARN for missing daemon.json, got %+v", missing)
	}

	noGC := filepath.Join(dir, "no-gc.json")
	if err := os.WriteFile(noGC, []byte(`{"insecure-registries":["example:5000"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if f := InspectDockerConfig(noGC); f.Status != StatusWarn {
		t.Fatalf("expected WARN when builder.gc missing, got %+v", f)
	}

	withGC := filepath.Join(dir, "with-gc.json")
	if err := os.WriteFile(withGC, []byte(`{"builder":{"gc":{"enabled":true,"defaultKeepStorage":"20GB"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if f := InspectDockerConfig(withGC); f.Status != StatusOK {
		t.Fatalf("expected OK when builder.gc enabled, got %+v", f)
	}
}
