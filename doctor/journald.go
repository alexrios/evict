package doctor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

	var missing []string
	if limits.SystemMaxUse == "" {
		missing = append(missing, "SystemMaxUse")
	}
	if limits.MaxRetentionSec == "" {
		missing = append(missing, "MaxRetentionSec")
	}
	if len(missing) == 0 {
		return Finding{
			Name:    "journald",
			Status:  StatusOK,
			Message: fmt.Sprintf("SystemMaxUse=%s, MaxRetentionSec=%s", limits.SystemMaxUse, limits.MaxRetentionSec),
		}
	}
	return Finding{
		Name:       "journald",
		Status:     StatusWarn,
		Message:    fmt.Sprintf("missing journald limit(s): %s", strings.Join(missing, ", ")),
		Suggestion: "add SystemMaxUse=500M and MaxRetentionSec=14day in /etc/systemd/journald.conf.d/limits.conf",
	}
}

// ParseJournald merges [Journal] settings from confPath followed by sorted *.conf files in dropInDir.
func ParseJournald(confPath, dropInDir string) (JournaldLimits, error) {
	var files []string
	if _, err := os.Stat(confPath); err == nil {
		files = append(files, confPath)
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
