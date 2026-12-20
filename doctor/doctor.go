// Package doctor audits system and tool cache retention policies.
package doctor

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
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

// RunWithChecks executes configured diagnostic checks followed by cache cap checks.
func RunWithChecks(targets []paths.Target, checks []CheckSpec) []Finding {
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
			findings = append(findings, checkDocker("/etc/docker/daemon.json"))
		case "env":
			findings = append(findings, checkEnv(c))
		case "command":
			findings = append(findings, checkCommand(c))
		}
	}

	for _, t := range targets {
		scan, err := cache.Scan(t.Dir)
		if err != nil {
			findings = append(findings, Finding{
				Name:    "cache:" + t.Name,
				Status:  StatusWarn,
				Message: fmt.Sprintf("could not scan %s: %v", t.Dir, err),
			})
			continue
		}
		if !scan.Exists {
			continue
		}
		if t.MaxBytes > 0 && scan.TotalBytes > t.MaxBytes {
			suggestion := "run: evict run"
			fixCmd := []string{"evict", "run"}
			if len(t.PruneCmd) > 0 {
				suggestion = "run: " + strings.Join(t.PruneCmd, " ")
				fixCmd = slices.Clone(t.PruneCmd)
			}
			findings = append(findings, Finding{
				Name:       "cache:" + t.Name,
				Status:     StatusWarn,
				Message:    fmt.Sprintf("%s is %s (limit %s)", t.Dir, formatBytes(scan.TotalBytes), formatBytes(t.MaxBytes)),
				Suggestion: suggestion,
				FixCmd:     fixCmd,
			})
			continue
		}
		findings = append(findings, Finding{
			Name:    "cache:" + t.Name,
			Status:  StatusOK,
			Message: fmt.Sprintf("%s is %s (limit %s)", t.Dir, formatBytes(scan.TotalBytes), formatBytes(t.MaxBytes)),
		})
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
		if exitErr, ok := err.(*exec.ExitError); ok {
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
	)
	switch {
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
