package compositor

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const fake = `#!/bin/sh
case "$*" in
  "msg -j windows"|"-j clients"|"-t get_tree -r") cat "$FAKE_WINDOWS" ;;
  *) echo "$*" >> "$FAKE_LOG" ;;
esac
`

func TestCompositor(t *testing.T) {
	tmp := t.TempDir()
	windows := filepath.Join(tmp, "windows.json")
	log := filepath.Join(tmp, "log")
	t.Setenv("FAKE_WINDOWS", windows)
	t.Setenv("FAKE_LOG", log)
	FindTimeout = 500 * time.Millisecond
	t.Setenv("SWAYSOCK", "")
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "empty-runtime"))
	calls := func() []string {
		raw, err := os.ReadFile(log)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	}
	set := func(j string) { os.Remove(log); os.WriteFile(windows, []byte(j), 0o600) }
	eq := func(name string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v want %v (calls %q)", name, got, want, calls())
		}
	}
	install := func(dir, name string) {
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(fake), 0o755)
	}
	install(filepath.Join(tmp, "niri-bin"), "niri")
	t.Setenv("PATH", filepath.Join(tmp, "niri-bin")+":/usr/bin:/bin")
	t.Setenv("NIRI_SOCKET", filepath.Join(tmp, "niri.sock"))

	set(`[{"id": 3, "title": "New download — Aria Download Manager — Mozilla Firefox", "is_floating": true},
	{"id": 7, "title": "Extension: (Aria Download Manager) - New download — Aria Download Manager — Mozilla Firefox", "is_floating": false},
	{"id": 9, "title": "Aria Download Manager — Mozilla Firefox", "is_floating": false}]`)
	eq("float", FloatWindow("New download — Aria Download Manager", 640, 700, false), "niri")
	eq("float calls", calls(), []string{"msg action move-window-to-floating --id 7", "msg action set-window-width --id 7 640",
		"msg action set-window-height --id 7 700", "msg action center-window --id 7"})
	os.Remove(log)
	eq("exact", FloatWindow("Aria Download Manager", 0, 0, true), "")
	eq("exact calls", calls(), []string(nil))

	set(`[{"id": 3, "title": "Aria Download Manager", "is_floating": true}]`)
	began := time.Now()
	eq("floating ends", FloatWindow("Aria Download Manager", 0, 0, true), "")
	if time.Since(began) > 400*time.Millisecond {
		t.Error("wait not ended")
	}

	set(`[{"id": 4, "title": "Aria Download Manager", "is_floating": true, "layout": {"window_size": [1120, 820], "tile_pos_in_workspace_view": [400, 60]}}]`)
	eq("max", ToggleMaximize("Aria Download Manager", true), map[string]any{"by": "niri", "maximized": true})
	eq("max calls", calls(), []string{"msg action move-window-to-tiling --id 4", "msg action focus-window --id 4", "msg action maximize-column"})
	set(`[{"id": 4, "title": "Aria Download Manager", "is_floating": true, "layout": {"window_size": [1120, 820], "tile_pos_in_workspace_view": [8, 46]}}]`)
	eq("unmax", ToggleMaximize("Aria Download Manager", true), map[string]any{"by": "niri", "maximized": false})
	eq("unmax calls", calls(), []string{"msg action focus-window --id 4", "msg action maximize-column",
		"msg action move-window-to-floating --id 4", "msg action set-window-width --id 4 1120",
		"msg action set-window-height --id 4 820", "msg action move-floating-window --id 4 -x +392 -y +14"})

	for w, v := range map[string]string{"half": "50%", "two-thirds": "66.667%", "full": "100%"} {
		set(`[{"id": 9, "title": "Aria Download Manager", "is_floating": false}]`)
		eq("column "+w, SizeColumn("Aria Download Manager", w, true), map[string]any{"by": "niri", "maximized": false})
		eq("column calls "+w, calls(), []string{"msg action set-window-width --id 9 " + v})
	}
	set(`[{"id": 3, "title": "old.zip — Aria Download Manager", "is_floating": true},{"id": 4, "title": "pack.zip — Aria Download Manager", "is_floating": true}]`)
	eq("resize", ResizeWindow("pack.zip — Aria Download Manager", 640, 310, true), "niri")
	eq("resize calls", calls(), []string{"msg action set-window-width --id 4 640", "msg action set-window-height --id 4 310"})
	set(`[{"id": 7, "title": "Aria Download Manager", "is_floating": true, "is_focused": false}]`)
	eq("focus", FocusWindow("Aria Download Manager", true), map[string]any{"by": "niri", "found": true, "wasFocused": false})

	os.Unsetenv("NIRI_SOCKET")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "empty-runtime"))
	install(filepath.Join(tmp, "hypr-bin"), "hyprctl")
	t.Setenv("PATH", filepath.Join(tmp, "hypr-bin")+":/usr/bin:/bin")
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "abc")
	set(`[{"address": "0x55", "title": "New download — Aria Download Manager - Chromium", "floating": false}]`)
	eq("hypr float", FloatWindow("New download — Aria Download Manager", 640, 700, false), "hyprland")
	eq("hypr float calls", calls(), []string{"dispatch setfloating address:0x55", "dispatch resizewindowpixel exact 640 700,address:0x55",
		"dispatch focuswindow address:0x55", "dispatch centerwindow"})
	set(`[{"address": "0x66", "title": "Aria Download Manager", "fullscreen": 0}]`)
	eq("hypr max", ToggleMaximize("Aria Download Manager", true), map[string]any{"by": "hyprland", "maximized": true})
	set(`[{"address": "0x77", "title": "Aria Download Manager", "focusHistoryID": 3}]`)
	eq("hypr focus", FocusWindow("Aria Download Manager", true), map[string]any{"by": "hyprland", "found": true, "wasFocused": false})
	eq("hypr focus calls", calls(), []string{"dispatch focuswindow address:0x77"})
	set(`[{"address": "0x77", "title": "Aria Download Manager", "focusHistoryID": 0}]`)
	eq("hypr focused", FocusWindow("Aria Download Manager", true)["wasFocused"], true)
	set(`[{"address": "0x88", "title": "Aria Download Manager", "floating": false}]`)
	eq("hypr full", SizeColumn("Aria Download Manager", "full", true), map[string]any{"by": "hyprland", "maximized": true})
	os.Remove(log)
	eq("hypr half", SizeColumn("Aria Download Manager", "half", true)["by"], "")

	os.Unsetenv("HYPRLAND_INSTANCE_SIGNATURE")
	install(filepath.Join(tmp, "sway-bin"), "swaymsg")
	t.Setenv("PATH", filepath.Join(tmp, "sway-bin")+":/usr/bin:/bin")
	t.Setenv("SWAYSOCK", filepath.Join(tmp, "sway.sock"))
	tree := func(tiled, floating string) string {
		return `{"type": "root", "id": 1, "nodes": [{"type": "output", "id": 2, "nodes": [
		{"type": "workspace", "id": 3, "rect": {"x": 0, "y": 30, "width": 1280, "height": 770},
		 "nodes": [{"type": "con", "id": 5, "nodes": [` + tiled + `]}], "floating_nodes": [` + floating + `]}]}]}`
	}
	view := func(id int, typ, name string, focused bool) string {
		return fmt.Sprintf(`{"type": %q, "id": %d, "pid": 100, "name": %q, "focused": %v, "nodes": [],
		"rect": {"x": 80, "y": 70, "width": 1120, "height": 720}}`, typ, id, name, focused)
	}
	set(tree(view(8, "con", "New download — Aria Download Manager - Chromium", false), ""))
	eq("sway float", FloatWindow("New download — Aria Download Manager", 640, 700, false), "sway")
	eq("sway float calls", calls(), []string{"[con_id=8] floating enable, resize set 640 px 700 px, move position center"})
	set(tree("", view(9, "floating_con", "Aria Download Manager", true)))
	eq("sway floating ends", FloatWindow("Aria Download Manager", 0, 0, true), "")
	eq("sway focused", FocusWindow("Aria Download Manager", true), map[string]any{"by": "sway", "found": true, "wasFocused": true})
	eq("sway fill", ToggleMaximize("Aria Download Manager", true), map[string]any{"by": "sway", "maximized": true})
	eq("sway fill calls", calls(), []string{"[con_id=9] resize set 1280 px 770 px, move absolute position 0 30, focus"})
	os.Remove(log)
	eq("sway restore", ToggleMaximize("Aria Download Manager", true), map[string]any{"by": "sway", "maximized": false})
	eq("sway restore calls", calls(), []string{"[con_id=9] resize set 1120 px 720 px, move absolute position 80 70"})
	set(tree(view(10, "con", "Aria Download Manager", false), ""))
	eq("sway tiled fill", ToggleMaximize("Aria Download Manager", true)["maximized"], true)
	eq("sway tiled fill calls", calls(), []string{"[con_id=10] floating enable, resize set 1280 px 770 px, move absolute position 0 30, focus"})
	os.Remove(log)
	ToggleMaximize("Aria Download Manager", true)
	eq("sway tiled restore calls", calls(), []string{"[con_id=10] floating disable"})
	os.Remove(log)
	eq("sway column", SizeColumn("Aria Download Manager", "two-thirds", true)["by"], "sway")
	eq("sway column calls", calls(), []string{"[con_id=10] resize set width 67 ppt"})
	os.Remove(log)
	eq("sway focus", FocusWindow("Aria Download Manager", true)["wasFocused"], false)
	eq("sway focus calls", calls(), []string{"[con_id=10] focus"})
	os.Remove(log)
	eq("sway resize", ResizeWindow("Aria Download Manager", 900, 500, true), "sway")
	eq("sway resize calls", calls(), []string{"[con_id=10] resize set 900 px 500 px"})
}
