package doctor

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strings"
)

type dockerDaemonConfig struct {
	Builder struct {
		GC struct {
			Enabled            bool   `json:"enabled"`
			DefaultKeepStorage string `json:"defaultKeepStorage"`
		} `json:"gc"`
	} `json:"builder"`
}

// InspectDockerConfig checks daemonJSONPath for an enabled BuildKit GC policy.
func InspectDockerConfig(daemonJSONPath string) Finding {
	data, err := os.ReadFile(daemonJSONPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Finding{
				Name:       "docker",
				Status:     StatusWarn,
				Message:    fmt.Sprintf("%s not found (no BuildKit GC policy configured)", daemonJSONPath),
				Suggestion: fmt.Sprintf(`configure {"builder":{"gc":{"enabled":true,"defaultKeepStorage":"20GB"}}} in %s`, daemonJSONPath),
			}
		}
		return Finding{
			Name:    "docker",
			Status:  StatusWarn,
			Message: fmt.Sprintf("could not read %s: %v", daemonJSONPath, err),
		}
	}

	var cfg dockerDaemonConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Finding{
			Name:    "docker",
			Status:  StatusWarn,
			Message: fmt.Sprintf("invalid JSON in %s: %v", daemonJSONPath, err),
		}
	}

	keep := strings.TrimSpace(cfg.Builder.GC.DefaultKeepStorage)
	if !cfg.Builder.GC.Enabled || keep == "" {
		var missing []string
		if !cfg.Builder.GC.Enabled {
			missing = append(missing, "builder.gc.enabled=true")
		}
		if keep == "" {
			missing = append(missing, "builder.gc.defaultKeepStorage")
		}
		return Finding{
			Name:       "docker",
			Status:     StatusWarn,
			Message:    fmt.Sprintf("no complete BuildKit GC policy in %s (missing: %s)", daemonJSONPath, strings.Join(missing, ", ")),
			Suggestion: fmt.Sprintf(`add "builder": {"gc": {"enabled": true, "defaultKeepStorage": "20GB"}} to %s and reload docker`, daemonJSONPath),
		}
	}
	if !isPositiveSize(keep) {
		return Finding{
			Name:       "docker",
			Status:     StatusWarn,
			Message:    fmt.Sprintf("invalid builder.gc.defaultKeepStorage %q in %s", keep, daemonJSONPath),
			Suggestion: fmt.Sprintf(`set "defaultKeepStorage" to a positive size such as "20GB" in %s and reload docker`, daemonJSONPath),
		}
	}

	return Finding{
		Name:    "docker",
		Status:  StatusOK,
		Message: fmt.Sprintf("BuildKit GC enabled (defaultKeepStorage=%s)", keep),
	}
}
