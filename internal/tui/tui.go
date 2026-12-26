// Package tui implements the interactive Limoni terminal UI for evict.
package tui

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/thebanri/limoni"

	"github.com/alexrios/evict/cache"
	"github.com/alexrios/evict/doctor"
	"github.com/alexrios/evict/paths"
)

type cacheRow struct {
	target  paths.Target
	bytes   int64
	exists  bool
	scanErr string
}

type refreshMsg struct {
	rows       []cacheRow
	totalBytes int64
	findings   []doctor.Finding
	warnings   int
	statusLine string
}

type model struct {
	targets    []paths.Target
	checks     []doctor.CheckSpec
	rows       []cacheRow
	totalBytes int64
	findings   []doctor.Finding
	warnings   int
	cursor     int
	statusLine string
	busy       bool
}

// Run launches the interactive Limoni TUI until the user quits or ctx is canceled.
func Run(ctx context.Context, targets []paths.Target, checks []doctor.CheckSpec) error {
	m := &model{
		targets:    targets,
		checks:     checks,
		statusLine: "Scanning caches and system policies...",
		busy:       true,
	}
	return limoni.RunProgram(ctx, m, limoni.WithProgramFPS(30))
}

func (m *model) Init() []limoni.Cmd {
	targets, checks := m.targets, m.checks
	return []limoni.Cmd{
		func(_ context.Context) limoni.Msg {
			return collectSnapshot(targets, checks, "Ready. Press [d] dry-run, [x] prune selected, [r] refresh, [q] quit.")
		},
	}
}

func (m *model) Update(msg limoni.Msg) limoni.UpdateResult {
	switch v := msg.(type) {
	case refreshMsg:
		m.rows = v.rows
		m.totalBytes = v.totalBytes
		m.findings = v.findings
		m.warnings = v.warnings
		m.statusLine = v.statusLine
		m.busy = false
		if len(m.rows) > 0 {
			m.cursor = min(m.cursor, len(m.rows)-1)
		} else {
			m.cursor = 0
		}
		return limoni.UpdateResult{Redraw: true}

	case limoni.KeyPressMsg:
		switch v.Key.Type {
		case limoni.KeyEsc:
			return limoni.UpdateResult{Quit: true}
		case limoni.KeyUp:
			return m.moveCursor(-1)
		case limoni.KeyDown:
			return m.moveCursor(1)
		case limoni.KeyRune:
			switch v.Key.Ch {
			case 'q', 'Q':
				return limoni.UpdateResult{Quit: true}
			case 'k', 'K':
				return m.moveCursor(-1)
			case 'j', 'J':
				return m.moveCursor(1)
			case 'r', 'R':
				if m.busy {
					return limoni.UpdateResult{}
				}
				m.busy = true
				m.statusLine = "Refreshing..."
				targets, checks := m.targets, m.checks
				return limoni.UpdateResult{
					Redraw: true,
					Commands: []limoni.Cmd{
						func(_ context.Context) limoni.Msg {
							return collectSnapshot(targets, checks, "Refreshed.")
						},
					},
				}
			case 'd', 'D':
				return m.triggerPrune(true)
			case 'x', 'X':
				return m.triggerPrune(false)
			}
		}
	}
	return limoni.UpdateResult{}
}

func (m *model) moveCursor(delta int) limoni.UpdateResult {
	if len(m.rows) == 0 {
		return limoni.UpdateResult{}
	}
	next := max(0, min(m.cursor+delta, len(m.rows)-1))
	if next == m.cursor {
		return limoni.UpdateResult{}
	}
	m.cursor = next
	return limoni.UpdateResult{Redraw: true}
}

func (m *model) triggerPrune(dryRun bool) limoni.UpdateResult {
	if m.busy || len(m.rows) == 0 || m.cursor >= len(m.rows) {
		return limoni.UpdateResult{}
	}
	row := m.rows[m.cursor]
	t := row.target
	m.busy = true
	if dryRun {
		m.statusLine = fmt.Sprintf("Dry-run pruning %s...", t.Name)
	} else {
		m.statusLine = fmt.Sprintf("Pruning %s...", t.Name)
	}
	targets, checks := m.targets, m.checks
	return limoni.UpdateResult{
		Redraw: true,
		Commands: []limoni.Cmd{
			func(_ context.Context) limoni.Msg {
				note := runTargetAction(t, dryRun)
				return collectSnapshot(targets, checks, note)
			},
		},
	}
}

func runTargetAction(t paths.Target, dryRun bool) string {
	if t.IsDirOnly {
		if len(t.PruneCmd) == 0 {
			return fmt.Sprintf("%s: no native prune command configured.", t.Name)
		}
		cmdStr := strings.Join(t.PruneCmd, " ")
		if dryRun {
			return fmt.Sprintf("%s (dry-run): would run `%s`", t.Name, cmdStr)
		}
		if _, err := exec.LookPath(t.PruneCmd[0]); err != nil {
			return fmt.Sprintf("%s: %s not found in PATH", t.Name, t.PruneCmd[0])
		}
		cmd := exec.Command(t.PruneCmd[0], t.PruneCmd[1:]...)
		if out, err := cmd.CombinedOutput(); err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return fmt.Sprintf("%s failed: %s", t.Name, msg)
		}
		return fmt.Sprintf("%s: ran `%s`", t.Name, cmdStr)
	}

	out, err := cache.Prune(cache.PruneInput{
		Dir:      t.Dir,
		MaxAge:   t.MaxAge,
		MaxBytes: t.MaxBytes,
		DryRun:   dryRun,
	})
	if err != nil {
		return fmt.Sprintf("%s prune warning: %v", t.Name, err)
	}
	if dryRun {
		return fmt.Sprintf("%s (dry-run): would reclaim %s (%d files)", t.Name, doctor.FormatBytes(out.ReclaimedBytes), out.RemovedFiles)
	}
	return fmt.Sprintf("%s: reclaimed %s (%d files)", t.Name, doctor.FormatBytes(out.ReclaimedBytes), out.RemovedFiles)
}

func collectSnapshot(targets []paths.Target, checks []doctor.CheckSpec, statusLine string) refreshMsg {
	var rows []cacheRow
	var total int64
	findings := doctor.RunChecks(checks)
	dirs := make([]string, len(targets))
	for i, t := range targets {
		dirs[i] = t.Dir
	}
	scans, errs := cache.ScanTotalsMany(dirs)

	for i, t := range targets {
		scan, err := scans[i], errs[i]
		if f, ok := doctor.CheckTarget(t, scan, err); ok {
			findings = append(findings, f)
		}
		if err != nil {
			rows = append(rows, cacheRow{target: t, exists: true, scanErr: err.Error()})
			continue
		}
		if !scan.Exists {
			continue
		}
		total += scan.TotalBytes
		rows = append(rows, cacheRow{
			target: t,
			bytes:  scan.TotalBytes,
			exists: true,
		})
	}

	var warnings int
	for _, f := range findings {
		if f.Status == doctor.StatusWarn {
			warnings++
		}
	}

	return refreshMsg{
		rows:       rows,
		totalBytes: total,
		findings:   findings,
		warnings:   warnings,
		statusLine: statusLine,
	}
}

func (m *model) View(frame *limoni.Frame) {
	accent := limoni.Style{Fg: limoni.RGB(0, 220, 180)}
	warnStyle := limoni.Style{Fg: limoni.RGB(255, 190, 60)}
	muted := limoni.Style{Fg: limoni.RGB(130, 140, 155)}
	textStyle := limoni.Style{Fg: limoni.RGB(225, 230, 235)}

	rows := limoni.SplitVertical(frame.Area(),
		limoni.Fixed(3),
		limoni.Fill(),
		limoni.Fixed(3),
	)

	headerTitle := fmt.Sprintf(" evict  |  Total: %s  |  Warnings: %d ", doctor.FormatBytes(m.totalBytes), m.warnings)
	headerStyle := accent
	if m.warnings > 0 {
		headerStyle = warnStyle
	}
	frame.RenderWidget(limoni.Block{
		Title:         headerTitle,
		Borders:       limoni.BorderAll,
		BorderSymbols: limoni.SymbolsRounded,
		BorderStyle:   headerStyle,
		Child: &limoni.Paragraph{
			Text:  m.statusLine,
			Style: textStyle,
		},
	}, rows[0])

	body := limoni.SplitVertical(rows[1],
		limoni.Percentage(58),
		limoni.Fill(),
	)

	frame.RenderWidget(limoni.Block{
		Title:         " Caches ",
		Borders:       limoni.BorderAll,
		BorderSymbols: limoni.SymbolsRounded,
		BorderStyle:   accent,
		PaddingLeft:   1,
		PaddingRight:  1,
		Child: &limoni.Paragraph{
			Text:  m.renderCaches(),
			Style: textStyle,
			Wrap:  false,
		},
	}, body[0])

	frame.RenderWidget(limoni.Block{
		Title:         " Doctor ",
		Borders:       limoni.BorderAll,
		BorderSymbols: limoni.SymbolsRounded,
		BorderStyle:   headerStyle,
		PaddingLeft:   1,
		PaddingRight:  1,
		Child: &limoni.Paragraph{
			Text:  m.renderDoctor(),
			Style: textStyle,
			Wrap:  true,
		},
	}, body[1])

	frame.RenderWidget(limoni.Block{
		Title:         " Keys ",
		Borders:       limoni.BorderAll,
		BorderSymbols: limoni.SymbolsRounded,
		BorderStyle:   muted,
		PaddingLeft:   1,
		Child: &limoni.Paragraph{
			Text:  "[↑/↓ or j/k] Select   [d] Dry-run prune   [x] Prune selected   [r] Refresh   [q/Esc] Quit",
			Style: muted,
		},
	}, rows[2])
}

func (m *model) renderCaches() string {
	if len(m.rows) == 0 {
		return "No managed cache directories found."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  %-10s %10s %10s  %-6s  %s\n", "TARGET", "SIZE", "LIMIT", "STATE", "PATH")
	for i, r := range m.rows {
		prefix := "  "
		if i == m.cursor {
			prefix = "> "
		}
		if r.scanErr != "" {
			fmt.Fprintf(&b, "%s%-10s %10s %10s  %-6s  %s\n", prefix, r.target.Name, "?", doctor.FormatBytes(r.target.MaxBytes), "ERR", r.scanErr)
			continue
		}
		state := "OK"
		if r.target.MaxBytes > 0 && r.bytes > r.target.MaxBytes {
			state = "OVER"
		}
		fmt.Fprintf(&b, "%s%-10s %10s %10s  %-6s  %s\n",
			prefix,
			r.target.Name,
			doctor.FormatBytes(r.bytes),
			doctor.FormatBytes(r.target.MaxBytes),
			state,
			r.target.Dir,
		)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func (m *model) renderDoctor() string {
	if len(m.findings) == 0 {
		return "No checks run yet."
	}
	var b strings.Builder
	for _, f := range m.findings {
		fmt.Fprintf(&b, "[%-4s] %-14s %s\n", f.Status, f.Name, f.Message)
		if f.Suggestion != "" {
			fmt.Fprintf(&b, "       -> %s\n", f.Suggestion)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}
