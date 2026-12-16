package appstart

import (
	"os"
	"strings"
	"testing"
)

func read(t *testing.T, p string) string {
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestAppstart(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	on, off := true, false
	check := func(name string, ok bool, detail ...any) {
		t.Helper()
		if !ok {
			t.Errorf("FAIL %s %v", name, detail)
		}
	}
	Uninstall()
	check("no login entry: start at login reads off", !Enabled())
	_, _ = Install(&on)
	menu, login := read(t, MenuFile()), read(t, AutostartFile())
	check("install writes the menu entry, without --at-login",
		strings.Contains(menu, "Exec=") && !strings.Contains(menu, "--at-login") && !strings.Contains(menu, "Hidden"), menu)
	check("and a login entry, on by default", Enabled() && strings.Contains(login, "--at-login"), login)
	check("the launcher path is written for the Exec key",
		strings.Contains(login, "Exec="+ExecQuote(Launcher())+" --at-login"), login)
	_ = SetEnabled(false)
	check("off keeps the entry with Hidden=true", !Enabled() && strings.Contains(read(t, AutostartFile()), "Hidden=true"))
	_, _ = Install(&on)
	check("a reinstall keeps the choice made in Settings", !Enabled())
	_ = SetEnabled(true)
	_, _ = Install(&off)
	check("either way round", Enabled())
	Uninstall()
	_, _ = Install(&off)
	check("install --no-autostart writes it off", exists(AutostartFile()) && !Enabled())
	_ = os.WriteFile(AutostartFile(), []byte("[Desktop Entry]\nType=Application\nX-GNOME-Autostart-enabled=false\n"), 0o644)
	check("an entry GNOME switched off reads off", !Enabled())
	Uninstall()
	check("uninstall removes both entries", !exists(MenuFile()) && !exists(AutostartFile()))
	check("quoting escapes what the Exec key reserves",
		ExecQuote(`/a b/$x"y%`) == `"/a b/\\$x\\"y%%"`, ExecQuote(`/a b/$x"y%`))
	check("a plain path stays bare, for xdg-open's generic mode",
		ExecQuote("/home/u/.local/share/aria-download-manager/open") == "/home/u/.local/share/aria-download-manager/open")
}
