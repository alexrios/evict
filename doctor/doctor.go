// Package doctor audits system and tool cache retention policies.
package doctor

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/alexrios/evict/cache"
	"github.com/alexrios/evict/paths"
)

// Status indicates the outcome of a doctor check.
type Status string

const (
	StatusOK   Status = "OK"
	StatusWarn Status = "WARN"
	StatusSkip Status = "SKIP"
)

// CheckSpec describes a single configurable doctor check.
type CheckSpec struct {
	Name       string
	Type       string // "journald" | "docker" | "env" | "command"
	OS         string
	Enabled    bool
	Var        string
	Cmd        []string
	ExpectExit int
	Message    string
	Suggestion string
}

// Finding describes the result of a single diagnostic check.
type Finding struct {
	Name       string
	Status     Status
	Message    string
	Suggestion string
	FixCmd     []string // optional executable command applied by `doctor --fix`
}

// DefaultChecks returns the built-in diagnostic checks for the current OS.
func DefaultChecks() []CheckSpec {
	var checks []CheckSpec
	if runtime.GOOS == "linux" {
		checks = append(checks, CheckSpec{
			Name:    "journald",
			Type:    "journald",
			OS:      "linux",
			Enabled: true,
		})
	}
	checks = append(checks, CheckSpec{
		Name:    "docker",
		Type:    "docker",
		Enabled: true,
	})
	return checks
}

// Run executes the default doctor checks plus cache cap checks.
func Run(targets []paths.Target) []Finding {
	return RunWithChecks(targets, DefaultChecks())
}

// RunChecks executes configured diagnostic checks without scanning cache directories.
func RunChecks(checks []CheckSpec) []Finding {
	var findings []Finding
	for _, c := range checks {
		if !c.Enabled {
			continue
		}
		if c.OS != "" && !strings.EqualFold(c.OS, runtime.GOOS) {
			continue
		}
		switch c.Type {
		case "journald":
			findings = append(findings, InspectJournald("/etc/systemd/journald.conf", "/etc/systemd/journald.conf.d"))
		case "docker":
			findings = append(findings, checkDocker(defaultDockerConfigPath()))
		case "env":
			findings = append(findings, checkEnv(c))
		case "command":
			findings = append(findings, checkCommand(c))
		}
	}
	return findings
}

// CheckTarget converts a single cache scan outcome into a doctor Finding.
// Missing directories return ok=false.
func CheckTarget(t paths.Target, scan cache.ScanResult, err error) (Finding, bool) {
	if err != nil {
		return Finding{
			Name:    "cache:" + t.Name,
			Status:  StatusWarn,
			Message: fmt.Sprintf("could not scan %s: %v", t.Dir, err),
		}, true
	}
	if !scan.Exists {
		return Finding{}, false
	}
	if t.MaxBytes > 0 && scan.TotalBytes > t.MaxBytes {
		suggestion := "run: evict run"
		fixCmd := []string{"evict", "run"}
		if len(t.PruneCmd) > 0 {
			suggestion = "run: " + strings.Join(t.PruneCmd, " ")
			fixCmd = slices.Clone(t.PruneCmd)
		}
		return Finding{
			Name:       "cache:" + t.Name,
			Status:     StatusWarn,
			Message:    fmt.Sprintf("%s is %s (limit %s)", t.Dir, formatBytes(scan.TotalBytes), formatBytes(t.MaxBytes)),
			Suggestion: suggestion,
			FixCmd:     fixCmd,
		}, true
	}
	return Finding{
		Name:    "cache:" + t.Name,
		Status:  StatusOK,
		Message: fmt.Sprintf("%s is %s (limit %s)", t.Dir, formatBytes(scan.TotalBytes), formatBytes(t.MaxBytes)),
	}, true
}

// RunWithChecks executes configured diagnostic checks followed by cache cap checks.
func RunWithChecks(targets []paths.Target, checks []CheckSpec) []Finding {
	findings := RunChecks(checks)
	dirs := make([]string, len(targets))
	for i, t := range targets {
		dirs[i] = t.Dir
	}
	scans, errs := cache.ScanTotalsMany(dirs)
	for i, t := range targets {
		if f, ok := CheckTarget(t, scans[i], errs[i]); ok {
			findings = append(findings, f)
		}
	}
	return findings
}

func checkEnv(c CheckSpec) Finding {
	if v := strings.TrimSpace(os.Getenv(c.Var)); v != "" {
		return Finding{
			Name:    c.Name,
			Status:  StatusOK,
			Message: fmt.Sprintf("%s=%s", c.Var, v),
		}
	}
	return Finding{
		Name:       c.Name,
		Status:     StatusWarn,
		Message:    fmt.Sprintf("%s is not set in the current environment", c.Var),
		Suggestion: c.Suggestion,
	}
}

func checkCommand(c CheckSpec) Finding {
	if len(c.Cmd) == 0 {
		return Finding{Name: c.Name, Status: StatusWarn, Message: "empty command in check config"}
	}
	if _, err := exec.LookPath(c.Cmd[0]); err != nil {
		return Finding{Name: c.Name, Status: StatusSkip, Message: fmt.Sprintf("%s not found in PATH", c.Cmd[0])}
	}
	cmd := exec.Command(c.Cmd[0], c.Cmd[1:]...)
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return Finding{Name: c.Name, Status: StatusWarn, Message: fmt.Sprintf("command failed: %v", err), Suggestion: c.Suggestion}
		}
	}
	msg := c.Message
	if msg == "" {
		msg = strings.Join(c.Cmd, " ")
	}
	if exitCode == c.ExpectExit {
		return Finding{Name: c.Name, Status: StatusOK, Message: msg}
	}
	return Finding{
		Name:       c.Name,
		Status:     StatusWarn,
		Message:    fmt.Sprintf("%s (exit %d, expected %d)", msg, exitCode, c.ExpectExit),
		Suggestion: c.Suggestion,
	}
}

func defaultDockerConfigPath() string {
	if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil {
			p := filepath.Join(home, ".docker", "daemon.json")
			if _, serr := os.Stat(p); serr == nil {
				return p
			}
			if _, serr := os.Stat("/etc/docker/daemon.json"); serr != nil {
				return p
			}
		}
	}
	return "/etc/docker/daemon.json"
}

func checkDocker(daemonJSONPath string) Finding {
	if _, err := exec.LookPath("docker"); err != nil {
		if _, statErr := os.Stat(daemonJSONPath); statErr != nil {
			return Finding{
				Name:    "docker",
				Status:  StatusSkip,
				Message: "docker not installed",
			}
		}
	}
	return InspectDockerConfig(daemonJSONPath)
}

// FormatBytes renders bytes using binary units (KiB, MiB, GiB).
func FormatBytes(b int64) string {
	return formatBytes(b)
}

func formatBytes(b int64) string {
	const (
		kib = int64(1 << 10)
		mib = int64(1 << 20)
		gib = int64(1 << 30)
		tib = int64(1 << 40)
	)
	switch {
	case b >= tib:
		return fmt.Sprintf("%.1f TiB", float64(b)/float64(tib))
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

var sizeSuffixes = []struct {
	suffix string
	mult   float64
}{
	{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
	{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3},
	{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10},
	{"B", 1},
}

func isPositiveSize(s string) bool {
	upper := strings.ToUpper(strings.TrimSpace(s))
	if upper == "" {
		return false
	}
	mult := 1.0
	numPart := upper
	for _, entry := range sizeSuffixes {
		if trimmed, ok := strings.CutSuffix(upper, entry.suffix); ok {
			numPart = strings.TrimSpace(trimmed)
			mult = entry.mult
			break
		}
	}
	v, err := strconv.ParseFloat(numPart, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return false
	}
	total := v * mult
	return !math.IsNaN(total) && !math.IsInf(total, 0) && total > 0
}
