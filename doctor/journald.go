package doctor

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// JournaldLimits captures the effective retention limits parsed from journald config files.
type JournaldLimits struct {
	SystemMaxUse    string
	MaxRetentionSec string
}

// InspectJournald reads confPath and any drop-in *.conf files in dropInDir
// and checks whether both SystemMaxUse and MaxRetentionSec are configured.
func InspectJournald(confPath, dropInDir string) Finding {
	limits, err := ParseJournald(confPath, dropInDir)
	if err != nil {
		return Finding{
			Name:    "journald",
			Status:  StatusWarn,
			Message: fmt.Sprintf("could not inspect journald config: %v", err),
		}
	}

	var problems []string
	if limits.SystemMaxUse == "" {
		problems = append(problems, "missing SystemMaxUse")
	} else if !isValidJournaldSize(limits.SystemMaxUse) {
		problems = append(problems, fmt.Sprintf("invalid SystemMaxUse=%q", limits.SystemMaxUse))
	}
	if limits.MaxRetentionSec == "" {
		problems = append(problems, "missing MaxRetentionSec")
	} else if !isValidJournaldRetention(limits.MaxRetentionSec) {
		problems = append(problems, fmt.Sprintf("invalid MaxRetentionSec=%q", limits.MaxRetentionSec))
	}
	if len(problems) == 0 {
		return Finding{
			Name:    "journald",
			Status:  StatusOK,
			Message: fmt.Sprintf("SystemMaxUse=%s, MaxRetentionSec=%s", limits.SystemMaxUse, limits.MaxRetentionSec),
		}
	}
	return Finding{
		Name:       "journald",
		Status:     StatusWarn,
		Message:    fmt.Sprintf("journald limit issue(s): %s", strings.Join(problems, ", ")),
		Suggestion: "add SystemMaxUse=500M and MaxRetentionSec=14day in /etc/systemd/journald.conf.d/limits.conf",
	}
}

func isValidJournaldSize(s string) bool {
	s = strings.TrimSpace(s)
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(pct), 64)
		return err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v <= 100
	}
	return isPositiveSize(s)
}

// Ordered longest-first so e.g. "day" matches before "y" and "sec" before "s".
var journaldTimeSuffixes = []string{
	"seconds", "minutes", "second", "minute", "months", "hours", "weeks", "years",
	"month", "hour", "week", "year", "days", "msec", "usec",
	"day", "min", "sec", "hr", "ms", "us",
	"y", "M", "w", "d", "h", "m", "s",
}

// isValidJournaldRetention validates single and compound systemd.time(7) spans
// such as "14day", "1month 2weeks", "2w 3d", or "3600", requiring a positive total.
func isValidJournaldRetention(s string) bool {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return false
	}
	var total float64
	for i := 0; i < len(fields); i++ {
		tok := fields[i]
		numPart, suf, hasSuffix := splitJournaldTimeToken(tok)
		if !hasSuffix && i+1 < len(fields) {
			if _, ok := journaldUnitMultiplier(fields[i+1]); ok {
				suf = fields[i+1]
				hasSuffix = true
				i++
			}
		}
		v, err := strconv.ParseFloat(numPart, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
		mult := 1.0
		if hasSuffix {
			m, ok := journaldUnitMultiplier(suf)
			if !ok {
				return false
			}
			mult = m
		}
		total += v * mult
	}
	return !math.IsNaN(total) && !math.IsInf(total, 0) && total > 0
}

func splitJournaldTimeToken(tok string) (numPart, suf string, hasSuffix bool) {
	for _, candidate := range journaldTimeSuffixes {
		if trimmed, ok := strings.CutSuffix(tok, candidate); ok && trimmed != "" {
			return trimmed, candidate, true
		}
	}
	return tok, "", false
}

func journaldUnitMultiplier(u string) (float64, bool) {
	switch u {
	case "y", "year", "years":
		return 365.25 * 86400, true
	case "M", "month", "months":
		return 30.44 * 86400, true
	case "w", "week", "weeks":
		return 7 * 86400, true
	case "d", "day", "days":
		return 86400, true
	case "h", "hr", "hour", "hours":
		return 3600, true
	case "m", "min", "minute", "minutes":
		return 60, true
	case "s", "sec", "second", "seconds":
		return 1, true
	case "ms", "msec":
		return 1e-3, true
	case "us", "usec":
		return 1e-6, true
	default:
		return 0, false
	}
}

// ParseJournald merges [Journal] settings from confPath followed by sorted *.conf files in dropInDir.
func ParseJournald(confPath, dropInDir string) (JournaldLimits, error) {
	var files []string
	if _, err := os.Stat(confPath); err == nil {
		files = append(files, confPath)
	} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
		return JournaldLimits{}, fmt.Errorf("stat %s: %w", confPath, err)
	}
	if entries, err := os.ReadDir(dropInDir); err == nil {
		var dropIns []string
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
				continue
			}
			dropIns = append(dropIns, filepath.Join(dropInDir, e.Name()))
		}
		slices.Sort(dropIns)
		files = append(files, dropIns...)
	} else if !errors.Is(err, os.ErrNotExist) {
		return JournaldLimits{}, fmt.Errorf("read %s: %w", dropInDir, err)
	}

	var limits JournaldLimits
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				continue
			}
			return JournaldLimits{}, fmt.Errorf("read %s: %w", f, err)
		}
		applyJournaldConfig(&limits, string(data))
	}
	return limits, nil
}

func applyJournaldConfig(limits *JournaldLimits, content string) {
	inJournalSection := false
	for raw := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inJournalSection = strings.EqualFold(strings.TrimSpace(line[1:len(line)-1]), "Journal")
			continue
		}
		if !inJournalSection {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "SystemMaxUse":
			limits.SystemMaxUse = val
		case "MaxRetentionSec":
			limits.MaxRetentionSec = val
		}
	}
}
