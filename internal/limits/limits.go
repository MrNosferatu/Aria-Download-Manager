// Package limits holds the config-only parts of slow mode and download-only
// torrents, which the aria2c command line needs before either feature runs.
package limits

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

const (
	// SlowKey and SlowLimitKey are slow mode's names in the settings forms.
	SlowKey      = "slow-mode"
	SlowLimitKey = "slow-mode-limit"
	// DefaultSlowLimit when none (or a bad one) is set.
	DefaultSlowLimit = "1M"
	// UploadFloor: aria2 has no "no upload" setting; 1 B/s is the lowest cap.
	UploadFloor = "1"
)

var speedRE = regexp.MustCompile(`^[1-9]\d*[KkMm]?$`)

// Truthy is str(value).strip().lower() in ("true","1","yes","on").
func Truthy(v any) bool {
	switch strings.ToLower(strings.TrimSpace(pyx.Str(v))) {
	case "true", "1", "yes", "on":
		return true
	}
	return false
}

// ValidSlowLimit returns a usable slow limit, upper-cased. 0 would be no limit.
func ValidSlowLimit(v any) (string, error) {
	text := ""
	if pyx.Truthy(v) {
		text = pyx.Str(v)
	}
	text = strings.ToUpper(strings.TrimSpace(text))
	if !speedRE.MatchString(text) {
		return "", fmt.Errorf("%s: a speed like 500K or 2M, above 0: %s", SlowLimitKey, pyRepr(v))
	}
	return text, nil
}

func pyRepr(v any) string {
	if s, ok := v.(string); ok {
		return "'" + strings.ReplaceAll(s, "'", `\'`) + "'"
	}
	return pyx.Str(v)
}

// SlowEnabled is slow_mode.enabled.
func SlowEnabled(cfg *config.Config) bool { return cfg.Bool("slow_mode.enabled", false) }

// SlowLimit is the slow limit in force while slow mode is on.
func SlowLimit(cfg *config.Config) string {
	l, err := ValidSlowLimit(cfg.GetOr("slow_mode.download_limit", DefaultSlowLimit))
	if err != nil {
		return DefaultSlowLimit
	}
	return l
}

// ConfiguredLimit is the normal download limit from Settings.
func ConfiguredLimit(cfg *config.Config) string {
	v := pyx.M(cfg.Get("aria2.options"))["max-overall-download-limit"]
	if !pyx.Truthy(v) {
		return "0"
	}
	return pyx.Str(v)
}

// LiveLimit is the download limit that should be in force right now.
func LiveLimit(cfg *config.Config) string {
	if SlowEnabled(cfg) {
		return SlowLimit(cfg)
	}
	return ConfiguredLimit(cfg)
}
