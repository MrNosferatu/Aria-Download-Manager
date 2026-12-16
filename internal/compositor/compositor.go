// Package compositor floats, sizes and focuses our own windows on niri,
// Hyprland and sway (a Wayland window cannot ask to float), and opens files and a
// native folder picker for the browser front-ends.
package compositor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// FindTimeout is how long to wait for a window to show up.
var FindTimeout = 3 * time.Second

func runtimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return d
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

func which(name string) bool { _, err := exec.LookPath(name); return err == nil }

func newestByMtime(paths []string) string {
	sort.SliceStable(paths, func(i, j int) bool { return mtime(paths[i]) < mtime(paths[j]) })
	if len(paths) == 0 {
		return ""
	}
	return paths[len(paths)-1]
}

func mtime(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.ModTime().UnixNano()
}

func globSorted(pattern string) []string {
	m, _ := filepath.Glob(pattern)
	sort.Strings(m)
	return m
}

// Env is the environment for a compositor command.
type Env []string

func environ(set map[string]string) Env {
	env := os.Environ()
	for k, v := range set {
		env = append(env, k+"="+v)
	}
	return env
}

// NiriEnv, or nil when niri is not there.
func NiriEnv() Env {
	if !which("niri") {
		return nil
	}
	if os.Getenv("NIRI_SOCKET") != "" {
		return environ(nil)
	}
	s := newestByMtime(globSorted(filepath.Join(runtimeDir(), "niri.*.sock")))
	if s == "" {
		return nil
	}
	return environ(map[string]string{"NIRI_SOCKET": s})
}

// HyprlandEnv, or nil when Hyprland is not there.
func HyprlandEnv() Env {
	if !which("hyprctl") {
		return nil
	}
	if os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") != "" {
		return environ(nil)
	}
	s := newestByMtime(globSorted(filepath.Join(runtimeDir(), "hypr", "*", ".socket.sock")))
	if s == "" {
		return nil
	}
	return environ(map[string]string{"HYPRLAND_INSTANCE_SIGNATURE": filepath.Base(filepath.Dir(s))})
}

func run(env Env, argv ...string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return -1, ""
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), string(out)
		}
		return -1, ""
	}
	return 0, strings.ToValidUTF8(string(out), "�")
}

func titleRE(part string, exact bool) *regexp.Regexp {
	esc := regexp.QuoteMeta(strings.TrimSpace(part))
	if exact {
		return regexp.MustCompile("^" + esc + "$")
	}
	return regexp.MustCompile(esc)
}

// windows lists the compositor's windows; ok false on unreadable output.
func windows(env Env, argv []string, title *regexp.Regexp, key string) ([]map[string]any, bool) {
	code, out := run(env, argv...)
	if code != 0 {
		return nil, true
	}
	if strings.TrimSpace(out) == "" {
		out = "[]"
	}
	v, err := pyx.Loads([]byte(out))
	if err != nil {
		return nil, false
	}
	if argv[0] == "swaymsg" {
		v = swayFlatten(v)
	}
	list, isList := v.([]any)
	if !isList {
		// Python iterated the value; a dict iterates keys (strings) and
		// .get then fails: unreadable.
		return nil, false
	}
	var matches []map[string]any
	for _, item := range list {
		w, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		t := ""
		if pyx.Truthy(w[key]) {
			t = pyx.Str(w[key])
		}
		if title.MatchString(t) {
			matches = append(matches, w)
		}
	}
	return matches, true
}

func find(env Env, argv []string, title *regexp.Regexp, key string, floatingEnds bool) map[string]any {
	deadline := time.Now().Add(FindTimeout)
	for {
		matches, ok := windows(env, argv, title, key)
		if !ok {
			return nil
		}
		var fresh []map[string]any
		for _, w := range matches {
			if !(pyx.Truthy(w["is_floating"]) || pyx.Truthy(w["floating"])) {
				fresh = append(fresh, w)
			}
		}
		if len(fresh) > 0 {
			return fresh[len(fresh)-1]
		}
		if len(matches) > 0 && floatingEnds {
			return nil
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func idStr(v any) string { return pyx.Str(v) }

var niriList = []string{"niri", "msg", "-j", "windows"}
var hyprList = []string{"hyprctl", "-j", "clients"}

// FloatWindow floats (sizes, centres) the newest tiled window with this
// title. Returns "niri", "hyprland" or "".
func FloatWindow(titlePart string, width, height int64, exact bool) string {
	if strings.TrimSpace(titlePart) == "" {
		return ""
	}
	title := titleRE(titlePart, exact)
	if env := NiriEnv(); env != nil {
		if w := find(env, niriList, title, "title", exact); w != nil && w["id"] != nil {
			wid := idStr(w["id"])
			run(env, "niri", "msg", "action", "move-window-to-floating", "--id", wid)
			if width != 0 && height != 0 {
				run(env, "niri", "msg", "action", "set-window-width", "--id", wid, strconv.FormatInt(width, 10))
				run(env, "niri", "msg", "action", "set-window-height", "--id", wid, strconv.FormatInt(height, 10))
			}
			run(env, "niri", "msg", "action", "center-window", "--id", wid)
			return "niri"
		}
	}
	if env := HyprlandEnv(); env != nil {
		if w := find(env, hyprList, title, "title", exact); w != nil && pyx.Truthy(w["address"]) {
			target := "address:" + pyx.Str(w["address"])
			run(env, "hyprctl", "dispatch", "setfloating", target)
			if width != 0 && height != 0 {
				run(env, "hyprctl", "dispatch", "resizewindowpixel", fmt.Sprintf("exact %d %d,%s", width, height, target))
			}
			run(env, "hyprctl", "dispatch", "focuswindow", target)
			run(env, "hyprctl", "dispatch", "centerwindow")
			return "hyprland"
		}
	}
	if env := SwayEnv(); env != nil && swayFloat(env, titlePart, width, height, exact) {
		return "sway"
	}
	return ""
}

func newest(env Env, argv []string, title *regexp.Regexp) map[string]any {
	m, ok := windows(env, argv, title, "title")
	if !ok || len(m) == 0 {
		return nil
	}
	return m[len(m)-1]
}

// ResizeWindow resizes the newest window with this title.
func ResizeWindow(titlePart string, width, height int64, exact bool) string {
	if strings.TrimSpace(titlePart) == "" || width <= 0 || height <= 0 {
		return ""
	}
	title := titleRE(titlePart, exact)
	if env := NiriEnv(); env != nil {
		if w := newest(env, niriList, title); w != nil && w["id"] != nil {
			wid := idStr(w["id"])
			run(env, "niri", "msg", "action", "set-window-width", "--id", wid, strconv.FormatInt(width, 10))
			run(env, "niri", "msg", "action", "set-window-height", "--id", wid, strconv.FormatInt(height, 10))
			return "niri"
		}
	}
	if env := HyprlandEnv(); env != nil {
		if w := newest(env, hyprList, title); w != nil && pyx.Truthy(w["address"]) {
			run(env, "hyprctl", "dispatch", "resizewindowpixel", fmt.Sprintf("exact %d %d,address:%s", width, height, pyx.Str(w["address"])))
			return "hyprland"
		}
	}
	if env := SwayEnv(); env != nil && swayResize(env, titlePart, width, height, exact) {
		return "sway"
	}
	return ""
}

// ColumnWidths the DankBar window's column can open at, tiled.
var ColumnWidths = map[string]string{"half": "50%", "two-thirds": "66.667%", "full": "100%"}

// SizeColumn gives a newly tiled window's column a width.
func SizeColumn(titlePart, width string, exact bool) map[string]any {
	none := map[string]any{"by": "", "maximized": false}
	value := ColumnWidths[width]
	if value == "" || strings.TrimSpace(titlePart) == "" {
		return none
	}
	title := titleRE(titlePart, exact)
	if env := NiriEnv(); env != nil {
		if w := find(env, niriList, title, "title", false); w != nil && w["id"] != nil {
			run(env, "niri", "msg", "action", "set-window-width", "--id", idStr(w["id"]), value)
			return map[string]any{"by": "niri", "maximized": false}
		}
	}
	if env := HyprlandEnv(); env != nil && width == "full" {
		if w := find(env, hyprList, title, "title", false); w != nil && pyx.Truthy(w["address"]) {
			run(env, "hyprctl", "dispatch", "focuswindow", "address:"+pyx.Str(w["address"]))
			run(env, "hyprctl", "dispatch", "fullscreen", "1")
			return map[string]any{"by": "hyprland", "maximized": true}
		}
	}
	if env := SwayEnv(); env != nil && swayColumn(env, titlePart, width, exact) {
		return map[string]any{"by": "sway", "maximized": false}
	}
	return none
}

type unfilledEntry struct {
	w, h   int64
	before []any
}

var (
	unfilledMu sync.Mutex
	unfilled   = map[int64]unfilledEntry{}
)

func niriWindow(env Env, wid int64) map[string]any {
	code, out := run(env, niriList...)
	if code != 0 {
		return nil
	}
	if strings.TrimSpace(out) == "" {
		out = "[]"
	}
	v, err := pyx.Loads([]byte(out))
	if err != nil {
		return nil
	}
	for _, item := range pyx.L(v) {
		if w, ok := item.(map[string]any); ok {
			if id, ok := pyx.Int(w["id"]); ok && id == wid {
				if _, isBool := w["id"].(bool); !isBool {
					return w
				}
			}
		}
	}
	return nil
}

func intOf(v any) int64 { n, _ := pyx.Int(v); return n }

// ToggleMaximize fills the screen with our window, or puts it back.
func ToggleMaximize(titlePart string, exact bool) map[string]any {
	title := titleRE(titlePart, exact)
	if env := NiriEnv(); env != nil {
		matches, _ := windows(env, niriList, title, "title")
		if len(matches) > 0 && matches[len(matches)-1]["id"] != nil {
			w := matches[len(matches)-1]
			wid := intOf(w["id"])
			arg := strconv.FormatInt(wid, 10)
			unfilledMu.Lock()
			prev, had := unfilled[wid]
			if had {
				delete(unfilled, wid)
			}
			unfilledMu.Unlock()
			if had {
				run(env, "niri", "msg", "action", "focus-window", "--id", arg)
				run(env, "niri", "msg", "action", "maximize-column")
				run(env, "niri", "msg", "action", "move-window-to-floating", "--id", arg)
				run(env, "niri", "msg", "action", "set-window-width", "--id", arg, strconv.FormatInt(prev.w, 10))
				run(env, "niri", "msg", "action", "set-window-height", "--id", arg, strconv.FormatInt(prev.h, 10))
				var now []any
				if nw := niriWindow(env, wid); nw != nil {
					now = pyx.L(pyx.M(nw["layout"])["tile_pos_in_workspace_view"])
				}
				if len(prev.before) >= 2 && len(now) >= 2 {
					dx := pyx.RoundInt(pyx.FloatOr(prev.before[0], 0) - pyx.FloatOr(now[0], 0))
					dy := pyx.RoundInt(pyx.FloatOr(prev.before[1], 0) - pyx.FloatOr(now[1], 0))
					run(env, "niri", "msg", "action", "move-floating-window", "--id", arg,
						"-x", fmt.Sprintf("%+d", dx), "-y", fmt.Sprintf("%+d", dy))
				} else {
					run(env, "niri", "msg", "action", "center-window", "--id", arg)
				}
				return map[string]any{"by": "niri", "maximized": false}
			}
			if !pyx.Truthy(w["is_floating"]) {
				run(env, "niri", "msg", "action", "focus-window", "--id", arg)
				run(env, "niri", "msg", "action", "maximize-column")
				return map[string]any{"by": "niri", "maximized": nil}
			}
			layout := pyx.M(w["layout"])
			size := pyx.L(layout["window_size"])
			sw, sh := int64(0), int64(0)
			if len(size) >= 2 {
				sw, sh = intOf(size[0]), intOf(size[1])
			}
			if sw == 0 {
				sw = 1120
			}
			if sh == 0 {
				sh = 820
			}
			unfilledMu.Lock()
			unfilled[wid] = unfilledEntry{sw, sh, pyx.L(layout["tile_pos_in_workspace_view"])}
			unfilledMu.Unlock()
			run(env, "niri", "msg", "action", "move-window-to-tiling", "--id", arg)
			run(env, "niri", "msg", "action", "focus-window", "--id", arg)
			run(env, "niri", "msg", "action", "maximize-column")
			return map[string]any{"by": "niri", "maximized": true}
		}
	}
	if env := HyprlandEnv(); env != nil {
		matches, _ := windows(env, hyprList, title, "title")
		if len(matches) > 0 && pyx.Truthy(matches[len(matches)-1]["address"]) {
			w := matches[len(matches)-1]
			run(env, "hyprctl", "dispatch", "focuswindow", "address:"+pyx.Str(w["address"]))
			run(env, "hyprctl", "dispatch", "fullscreen", "1")
			return map[string]any{"by": "hyprland", "maximized": !pyx.Truthy(w["fullscreen"])}
		}
	}
	if env := SwayEnv(); env != nil {
		if done, filled := swayToggleFill(env, titlePart, exact); done {
			return map[string]any{"by": "sway", "maximized": filled}
		}
	}
	return map[string]any{"by": "", "maximized": nil}
}

// FocusWindow brings our window to the user.
func FocusWindow(titlePart string, exact bool) map[string]any {
	title := titleRE(titlePart, exact)
	res := func(by string, found, was bool) map[string]any {
		return map[string]any{"by": by, "found": found, "wasFocused": was}
	}
	if env := NiriEnv(); env != nil {
		matches, _ := windows(env, niriList, title, "title")
		if len(matches) > 0 {
			w := matches[len(matches)-1]
			if pyx.Truthy(w["is_focused"]) {
				return res("niri", true, true)
			}
			run(env, "niri", "msg", "action", "focus-window", "--id", idStr(w["id"]))
			return res("niri", true, false)
		}
		return res("niri", false, false)
	}
	if env := HyprlandEnv(); env != nil {
		matches, _ := windows(env, hyprList, title, "title")
		if len(matches) > 0 {
			w := matches[len(matches)-1]
			switch f := w["focusHistoryID"].(type) {
			case int64:
				if f == 0 {
					return res("hyprland", true, true)
				}
			case float64:
				if f == 0 {
					return res("hyprland", true, true)
				}
			case bool:
				if !f {
					return res("hyprland", true, true)
				}
			}
			run(env, "hyprctl", "dispatch", "focuswindow", "address:"+pyx.Str(w["address"]))
			return res("hyprland", true, false)
		}
		return res("hyprland", false, false)
	}
	if env := SwayEnv(); env != nil {
		return swayFocus(env, titlePart, exact)
	}
	return res("", false, false)
}

type picker struct {
	name string
	argv func(start, title string) []string
}

var pickers = []picker{
	{"zenity", func(s, t string) []string {
		return []string{"zenity", "--file-selection", "--directory", "--title=" + t, "--filename=" + strings.TrimRight(s, "/") + "/"}
	}},
	{"kdialog", func(s, t string) []string { return []string{"kdialog", "--title", t, "--getexistingdirectory", s} }},
	{"yad", func(s, t string) []string {
		return []string{"yad", "--file", "--directory", "--title=" + t, "--filename=" + strings.TrimRight(s, "/") + "/"}
	}},
}

// PickerAvailable: zenity, kdialog or yad is installed.
func PickerAvailable() bool {
	for _, p := range pickers {
		if which(p.name) {
			return true
		}
	}
	return false
}

func displayEnv() []string {
	set := map[string]string{}
	if os.Getenv("WAYLAND_DISPLAY") == "" {
		for _, s := range globSorted(filepath.Join(runtimeDir(), "wayland-[0-9]*")) {
			if !strings.HasSuffix(s, ".lock") {
				set["WAYLAND_DISPLAY"] = filepath.Base(s)
				break
			}
		}
	}
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		set["XDG_RUNTIME_DIR"] = runtimeDir()
	}
	return environ(set)
}

// OpenPath opens a file or folder with xdg-open; false when gone or no xdg-open.
func OpenPath(path string) bool {
	if path == "" {
		return false
	}
	if _, err := os.Stat(path); err != nil {
		return false
	}
	bin, err := exec.LookPath("xdg-open")
	if err != nil {
		return false
	}
	cmd := exec.Command(bin, path)
	cmd.Env = displayEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() != nil {
		return false
	}
	go func() { _ = cmd.Wait() }()
	return true
}

// PickFolder asks for a folder: "" when cancelled; ok false with no picker.
func PickFolder(start, title string) (string, bool) {
	for _, p := range pickers {
		if !which(p.name) {
			continue
		}
		if start == "" {
			start = config.Expand("~")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 600*time.Second)
		argv := p.argv(start, title)
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = displayEnv()
		out, err := cmd.Output()
		timedOut := ctx.Err() != nil
		cancel()
		if timedOut {
			return "", true
		}
		chosen := strings.TrimRight(strings.TrimSpace(strings.ToValidUTF8(string(out), "�")), "|")
		if err == nil {
			if st, e := os.Stat(chosen); e == nil && st.IsDir() {
				return chosen, true
			}
		}
		return "", true
	}
	return "", false
}
