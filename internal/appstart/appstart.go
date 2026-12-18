// Package appstart writes the manager window's menu entry and its XDG
// autostart entry ("Start in the tray at login", option app-autostart). Off,
// the entry stays with Hidden=true so a reinstall keeps the choice.
package appstart

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

// Names.
const (
	AppDesktopID = "aria-download-manager-app.desktop"
	Key          = "app-autostart"
	AppName      = "Aria Download Manager"
)

// Launcher is app/aria-download-manager-app in the checkout.
func Launcher() string {
	return filepath.Join(config.ProjectDir(), "app", "aria-download-manager-app")
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return config.Expand(def)
}

// AutostartFile is the login entry.
func AutostartFile() string {
	return filepath.Join(envOr("XDG_CONFIG_HOME", "~/.config"), "autostart", AppDesktopID)
}

// MenuFile is the app menu entry.
func MenuFile() string {
	return filepath.Join(envOr("XDG_DATA_HOME", "~/.local/share"), "applications", AppDesktopID)
}

// ExecQuote is a path as an Exec= program. A plain path is left bare: the
// generic xdg-open (xdg-utils 1.1) does not understand quotes and would run
// the quote marks. Otherwise, inside double quotes \ " ` $ take a backslash;
// then the value's own escaping doubles every backslash, and % is %%.
func ExecQuote(path string) string {
	plain := path != ""
	for _, c := range path {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._+-,:@", c)) {
			plain = false
		}
	}
	if plain {
		return path
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range path {
		if strings.ContainsRune("\\\"`$", c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	b.WriteByte('"')
	return strings.ReplaceAll(strings.ReplaceAll(b.String(), "\\", "\\\\"), "%", "%%")
}

func entry(atLogin, hidden bool) string {
	exec := "Exec=" + ExecQuote(Launcher())
	if atLogin {
		exec += " --at-login"
	}
	lines := []string{"[Desktop Entry]", "Type=Application", "Name=" + AppName,
		"GenericName=Download Manager",
		"Comment=Downloads, torrents and the automatic actions of Aria Download Manager",
		exec, "Icon=folder-download", "Terminal=false", "Categories=Network;FileTransfer;",
		"StartupNotify=false", "StartupWMClass=aria-download-manager-app"}
	if atLogin {
		tf := func(b bool) string {
			if b {
				return "true"
			}
			return "false"
		}
		lines = append(lines, "X-GNOME-Autostart-enabled="+tf(!hidden), "Hidden="+tf(hidden))
	}
	return strings.Join(lines, "\n") + "\n"
}

// Enabled: is the app set to start (in the tray) at login?
func Enabled() bool {
	raw, err := os.ReadFile(AutostartFile())
	if err != nil {
		return false
	}
	keys := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "=") && !strings.HasPrefix(line, "#") {
			kv := strings.SplitN(line, "=", 2)
			keys[kv[0]] = kv[1]
		}
	}
	get := func(k, def string) string {
		if v, ok := keys[k]; ok {
			return strings.ToLower(strings.TrimSpace(v))
		}
		return def
	}
	return get("Hidden", "false") != "true" && get("X-GNOME-Autostart-enabled", "true") != "false"
}

// SetEnabled writes the login entry on or off.
func SetEnabled(on bool) error {
	p := AutostartFile()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(entry(true, !on)), 0o644)
}

// Install writes the menu entry and the login entry (autostart nil: leave
// the choice; otherwise only set where there is none yet).
func Install(autostart *bool) ([]string, error) {
	var report []string
	menu := MenuFile()
	if err := os.MkdirAll(filepath.Dir(menu), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(menu, []byte(entry(false, false)), 0o644); err != nil {
		return nil, err
	}
	report = append(report, "menu       "+menu)
	if p, err := exec.LookPath("update-desktop-database"); err == nil {
		_ = exec.Command(p, filepath.Dir(menu)).Run()
	}
	login := AutostartFile()
	_, statErr := os.Stat(login)
	var err error
	if autostart != nil && statErr != nil {
		err = SetEnabled(*autostart)
	} else {
		// Rewritten with the same choice: the checkout may have moved.
		err = SetEnabled(Enabled())
	}
	if err != nil {
		return report, err
	}
	state := "off"
	if Enabled() {
		state = "on"
	}
	report = append(report, "login      "+login+" ("+state+")")
	return report, nil
}

// Uninstall removes both entries.
func Uninstall() {
	_ = os.Remove(MenuFile())
	_ = os.Remove(AutostartFile())
}
