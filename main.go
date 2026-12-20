package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/alexrios/evict/cache"
	"github.com/alexrios/evict/config"
	"github.com/alexrios/evict/doctor"
	"github.com/alexrios/evict/internal/tui"
	"github.com/alexrios/evict/paths"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "status":
		os.Exit(cmdStatus(os.Args[2:]))
	case "run":
		os.Exit(cmdRun(os.Args[2:]))
	case "doctor":
		os.Exit(cmdDoctor(os.Args[2:]))
	case "tui":
		os.Exit(cmdTUI(os.Args[2:]))
	case "init":
		os.Exit(cmdInit(os.Args[2:]))
	case "version", "-v", "--version":
		fmt.Printf("evict %s\n", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "evict: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Println(`evict — cross-platform developer cache trimmer and policy checker

Usage:
  evict status [--json] [--config path]  Show current size and cap of managed caches
  evict run [--json] [flags]             Evict stale files by age and LRU size cap
  evict doctor [--json] [--fix] [--config path]  Audit policies and optionally apply fixes
  evict tui [--config path]              Launch the interactive Limoni terminal UI
  evict init [--force]                   Write a starter TOML config file
  evict version                          Print version and exit

Flags for "run":
  --dry-run                              Report what would be removed without deleting
  --max-age duration                     Override max file age (e.g. 720h; 0 keeps target default)
  --json                                 Emit structured JSON to stdout
  --config path                          Path to TOML config file`)
}

func loadResolved(configPath string) (config.Resolved, []doctor.CheckSpec, error) {
	resolved, err := config.Load(configPath)
	if err != nil {
		return config.Resolved{}, nil, err
	}
	specs := make([]doctor.CheckSpec, 0, len(resolved.Checks))
	for _, c := range resolved.Checks {
		enabled := true
		if c.Enabled != nil {
			enabled = *c.Enabled
		}
		expectExit := 0
		if c.ExpectExit != nil {
			expectExit = *c.ExpectExit
		}
		specs = append(specs, doctor.CheckSpec{
			Name:       c.Name,
			Type:       c.Type,
			OS:         c.OS,
			Enabled:    enabled,
			Var:        c.Var,
			Cmd:        c.Cmd,
			ExpectExit: expectExit,
			Message:    c.Message,
			Suggestion: c.Suggestion,
		})
	}
	return resolved, specs, nil
}

type statusItemJSON struct {
	Name       string `json:"name"`
	Category   string `json:"category,omitempty"`
	Path       string `json:"path"`
	Bytes      int64  `json:"bytes"`
	LimitBytes int64  `json:"limitBytes"`
	Size       string `json:"size"`
	Limit      string `json:"limit"`
	OverLimit  bool   `json:"overLimit"`
}

type statusReportJSON struct {
	Targets    []statusItemJSON `json:"targets"`
	TotalBytes int64            `json:"totalBytes"`
	Total      string           `json:"total"`
}

func cmdStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit structured JSON to stdout")
	cfgPath := fs.String("config", "", "path to TOML config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	resolved, _, err := loadResolved(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "evict: %v\n", err)
		return 1
	}

	report := statusReportJSON{Targets: []statusItemJSON{}}
	for _, t := range resolved.Targets {
		scan, err := cache.Scan(t.Dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: %s: %v\n", t.Name, err)
			continue
		}
		if !scan.Exists {
			continue
		}
		report.TotalBytes += scan.TotalBytes
		report.Targets = append(report.Targets, statusItemJSON{
			Name:       t.Name,
			Category:   t.Category,
			Path:       t.Dir,
			Bytes:      scan.TotalBytes,
			LimitBytes: t.MaxBytes,
			Size:       doctor.FormatBytes(scan.TotalBytes),
			Limit:      doctor.FormatBytes(t.MaxBytes),
			OverLimit:  t.MaxBytes > 0 && scan.TotalBytes > t.MaxBytes,
		})
	}
	report.Total = doctor.FormatBytes(report.TotalBytes)

	if *asJSON {
		return writeJSON(report)
	}

	c := newColorizer(os.Stdout)
	fmt.Println(c.dim(fmt.Sprintf("%-10s %10s %10s  %s", "TARGET", "SIZE", "LIMIT", "PATH")))
	for _, item := range report.Targets {
		line := fmt.Sprintf("%-10s %10s %10s  %s", item.Name, item.Size, item.Limit, item.Path)
		if item.OverLimit {
			fmt.Println(c.yellow(line))
		} else {
			fmt.Println(line)
		}
	}
	fmt.Println(c.boldCyan(fmt.Sprintf("%-10s %10s", "TOTAL", report.Total)))
	return 0
}

type runItemJSON struct {
	Name           string `json:"name"`
	Path           string `json:"path"`
	Mode           string `json:"mode"`
	BeforeBytes    int64  `json:"beforeBytes"`
	AfterBytes     int64  `json:"afterBytes"`
	ReclaimedBytes int64  `json:"reclaimedBytes"`
	RemovedFiles   int    `json:"removedFiles"`
	Command        string `json:"command,omitempty"`
	Error          string `json:"error,omitempty"`
}

type runReportJSON struct {
	DryRun              bool          `json:"dryRun"`
	Results             []runItemJSON `json:"results"`
	TotalReclaimedBytes int64         `json:"totalReclaimedBytes"`
	TotalReclaimed      string        `json:"totalReclaimed"`
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "report what would be removed without deleting")
	maxAgeOverride := fs.Duration("max-age", 0, "override max file age for all targets")
	asJSON := fs.Bool("json", false, "emit structured JSON to stdout")
	cfgPath := fs.String("config", "", "path to TOML config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	resolved, _, err := loadResolved(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "evict: %v\n", err)
		return 1
	}

	report := runReportJSON{
		DryRun:  *dryRun,
		Results: []runItemJSON{},
	}
	var exitCode int

	for _, t := range resolved.Targets {
		if t.IsDirOnly {
			if len(t.PruneCmd) == 0 {
				continue
			}
			item := runNativePrune(t, *dryRun, *asJSON)
			if item.Error != "" {
				exitCode = 1
			}
			if item.Command != "" {
				report.Results = append(report.Results, item)
			}
			continue
		}

		maxAge := cmp.Or(*maxAgeOverride, t.MaxAge)
		out, err := cache.Prune(cache.PruneInput{
			Dir:      t.Dir,
			MaxAge:   maxAge,
			MaxBytes: t.MaxBytes,
			DryRun:   *dryRun,
		})
		item := runItemJSON{
			Name:           t.Name,
			Path:           t.Dir,
			Mode:           "evict",
			BeforeBytes:    out.BeforeBytes,
			AfterBytes:     out.AfterBytes,
			ReclaimedBytes: out.ReclaimedBytes,
			RemovedFiles:   out.RemovedFiles,
		}
		if err != nil {
			item.Error = err.Error()
			exitCode = 1
			if !*asJSON {
				fmt.Fprintf(os.Stderr, "[WARN] %-10s %v\n", t.Name, err)
			}
		}
		if !out.Exists {
			continue
		}
		report.TotalReclaimedBytes += out.ReclaimedBytes
		report.Results = append(report.Results, item)

		if !*asJSON {
			verb := "reclaimed"
			if *dryRun {
				verb = "would reclaim"
			}
			fmt.Printf("[OK]   %-10s %s %s (%d files, %s -> %s)\n",
				t.Name,
				verb,
				doctor.FormatBytes(out.ReclaimedBytes),
				out.RemovedFiles,
				doctor.FormatBytes(out.BeforeBytes),
				doctor.FormatBytes(out.AfterBytes),
			)
		}
	}

	report.TotalReclaimed = doctor.FormatBytes(report.TotalReclaimedBytes)
	if *asJSON {
		if code := writeJSON(report); code != 0 {
			return code
		}
		return exitCode
	}

	verb := "Reclaimed"
	if *dryRun {
		verb = "Would reclaim"
	}
	fmt.Printf("\n%s %s across file-evicted caches.\n", verb, report.TotalReclaimed)
	return exitCode
}

func runNativePrune(t paths.Target, dryRun, asJSON bool) runItemJSON {
	item := runItemJSON{
		Name: t.Name,
		Path: t.Dir,
		Mode: "native",
	}
	if _, err := os.Stat(t.Dir); err != nil {
		return item
	}
	if _, err := exec.LookPath(t.PruneCmd[0]); err != nil {
		return item
	}
	cmdLine := strings.Join(t.PruneCmd, " ")
	item.Command = cmdLine

	if dryRun {
		if !asJSON {
			fmt.Printf("[DRY]  %-10s would run: %s\n", t.Name, cmdLine)
		}
		return item
	}
	if !asJSON {
		fmt.Printf("[RUN]  %-10s %s\n", t.Name, cmdLine)
	}
	cmd := exec.Command(t.PruneCmd[0], t.PruneCmd[1:]...)
	if asJSON {
		cmd.Stdout = os.Stderr
	} else {
		cmd.Stdout = os.Stdout
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		item.Error = err.Error()
		if !asJSON {
			fmt.Fprintf(os.Stderr, "[WARN] %-10s %v\n", t.Name, err)
		}
	}
	return item
}

type doctorFindingJSON struct {
	Name       string        `json:"name"`
	Status     doctor.Status `json:"status"`
	Message    string        `json:"message"`
	Suggestion string        `json:"suggestion,omitempty"`
}

type doctorReportJSON struct {
	Findings []doctorFindingJSON `json:"findings"`
	Warnings int                 `json:"warnings"`
}

type doctorFixResultJSON struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

type doctorFixReportJSON struct {
	Fixes    []doctorFixResultJSON `json:"fixes"`
	Failed   int                   `json:"failed"`
	Executed int                   `json:"executed"`
}

func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit structured JSON to stdout")
	fix := fs.Bool("fix", false, "run suggested fix commands for warnings")
	cfgPath := fs.String("config", "", "path to TOML config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	resolved, checks, err := loadResolved(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "evict: %v\n", err)
		return 1
	}

	findings := doctor.RunWithChecks(resolved.Targets, checks)
	if *fix {
		return runDoctorFixes(findings, *asJSON)
	}

	report := doctorReportJSON{Findings: make([]doctorFindingJSON, 0, len(findings))}
	for _, f := range findings {
		report.Findings = append(report.Findings, doctorFindingJSON{
			Name:       f.Name,
			Status:     f.Status,
			Message:    f.Message,
			Suggestion: f.Suggestion,
		})
		if f.Status == doctor.StatusWarn {
			report.Warnings++
		}
	}

	if *asJSON {
		if code := writeJSON(report); code != 0 {
			return code
		}
		if report.Warnings > 0 {
			return 1
		}
		return 0
	}

	c := newColorizer(os.Stdout)
	for _, f := range report.Findings {
		badge := fmt.Sprintf("[%-4s]", f.Status)
		switch f.Status {
		case doctor.StatusOK:
			badge = c.green(badge)
		case doctor.StatusWarn:
			badge = c.yellow(badge)
		case doctor.StatusSkip:
			badge = c.dim(badge)
		}
		fmt.Printf("%s %-14s %s\n", badge, f.Name, f.Message)
		if f.Suggestion != "" {
			fmt.Println(c.dim(fmt.Sprintf("       -> %s", f.Suggestion)))
		}
	}
	if report.Warnings > 0 {
		fmt.Printf("\n%s\n", c.yellow(fmt.Sprintf("%d warning(s) found.", report.Warnings)))
		return 1
	}
	fmt.Printf("\n%s\n", c.green("All checks passed."))
	return 0
}

func runDoctorFixes(findings []doctor.Finding, asJSON bool) int {
	c := newColorizer(os.Stdout)
	report := doctorFixReportJSON{Fixes: []doctorFixResultJSON{}}

	for _, f := range findings {
		if f.Status != doctor.StatusWarn || len(f.FixCmd) == 0 {
			continue
		}
		cmdLine := strings.Join(f.FixCmd, " ")
		report.Executed++

		res := doctorFixResultJSON{
			Name:    f.Name,
			Command: cmdLine,
			OK:      true,
		}

		bin := f.FixCmd[0]
		if bin == "evict" {
			if exe, err := os.Executable(); err == nil {
				bin = exe
			}
		}

		cmd := exec.Command(bin, f.FixCmd[1:]...)
		if asJSON {
			cmd.Stdout = os.Stderr
			cmd.Stderr = os.Stderr
		} else {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}

		if err := cmd.Run(); err != nil {
			res.OK = false
			res.Error = err.Error()
			report.Failed++
			if !asJSON {
				fmt.Printf("%s %-14s %s: %v\n", c.red("[FAIL]"), f.Name, cmdLine, err)
			}
		} else if !asJSON {
			fmt.Printf("%s %-14s %s\n", c.green("[OK  ]"), f.Name, cmdLine)
		}
		report.Fixes = append(report.Fixes, res)
	}

	if asJSON {
		if code := writeJSON(report); code != 0 {
			return code
		}
		if report.Failed > 0 {
			return 1
		}
		return 0
	}

	if report.Executed == 0 {
		fmt.Println("No fixable warnings found.")
		return 0
	}
	if report.Failed > 0 {
		fmt.Printf("\n%s\n", c.red(fmt.Sprintf("%d of %d fix(es) failed.", report.Failed, report.Executed)))
		return 1
	}
	fmt.Printf("\n%s\n", c.green(fmt.Sprintf("%d fix(es) applied successfully.", report.Executed)))
	return 0
}

func cmdTUI(args []string) int {
	fs := flag.NewFlagSet("tui", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to TOML config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	resolved, checks, err := loadResolved(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "evict: %v\n", err)
		return 1
	}
	if err := tui.Run(context.Background(), resolved.Targets, checks); err != nil {
		fmt.Fprintf(os.Stderr, "evict tui: %v\n", err)
		return 1
	}
	return 0
}

func cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	force := fs.Bool("force", false, "overwrite existing config file")
	cfgPath := fs.String("config", "", "path to TOML config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	target := *cfgPath
	if target == "" {
		target = config.DefaultPath()
	}
	if target == "" {
		fmt.Fprintln(os.Stderr, "evict: could not determine default config path")
		return 1
	}
	if !*force {
		if _, err := os.Stat(target); err == nil {
			fmt.Fprintf(os.Stderr, "evict: %s already exists (use --force to overwrite)\n", target)
			return 1
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "evict: %v\n", err)
		return 1
	}
	if err := os.WriteFile(target, []byte(config.DefaultTOML()), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "evict: %v\n", err)
		return 1
	}
	fmt.Printf("Wrote starter config to %s\n", target)
	return 0
}

func writeJSON(v any) int {
	data, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "evict: marshal json: %v\n", err)
		return 1
	}
	_, err = os.Stdout.Write(append(data, '\n'))
	if err != nil {
		fmt.Fprintf(os.Stderr, "evict: write json: %v\n", err)
		return 1
	}
	return 0
}

type colorizer struct {
	enabled bool
}

func newColorizer(f *os.File) colorizer {
	if _, noColor := os.LookupEnv("NO_COLOR"); noColor {
		return colorizer{}
	}
	if os.Getenv("TERM") == "dumb" {
		return colorizer{}
	}
	fi, err := f.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return colorizer{}
	}
	return colorizer{enabled: true}
}

func (c colorizer) wrap(code, s string) string {
	if !c.enabled {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (c colorizer) dim(s string) string      { return c.wrap("90", s) }
func (c colorizer) red(s string) string      { return c.wrap("31", s) }
func (c colorizer) green(s string) string    { return c.wrap("32", s) }
func (c colorizer) yellow(s string) string   { return c.wrap("33", s) }
func (c colorizer) boldCyan(s string) string { return c.wrap("1;36", s) }
