package compositor

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Sway has no maximize and opens windows tiled; its windows are found in
// the layout tree and moved by con_id.

var swayList = []string{"swaymsg", "-t", "get_tree", "-r"}

// SwayEnv, or nil when sway is not there.
func SwayEnv() Env {
	if !which("swaymsg") {
		return nil
	}
	if os.Getenv("SWAYSOCK") != "" {
		return environ(nil)
	}
	s := newestByMtime(globSorted(filepath.Join(runtimeDir(), "sway-ipc.*.sock")))
	if s == "" {
		return nil
	}
	return environ(map[string]string{"SWAYSOCK": s})
}

// swayFlatten turns get_tree into a list of windows, oldest first, each
// with id, title, floating, focused, rect and its workspace's rect.
func swayFlatten(tree any) []any {
	var out []map[string]any
	var walk func(n map[string]any, ws any)
	walk = func(n map[string]any, ws any) {
		if pyx.Str(n["type"]) == "workspace" {
			ws = n["rect"]
		}
		if _, view := n["pid"]; view && len(pyx.L(n["nodes"])) == 0 {
			out = append(out, map[string]any{
				"id":       n["id"],
				"title":    n["name"],
				"floating": pyx.Str(n["type"]) == "floating_con",
				"focused":  n["focused"],
				"rect":     n["rect"],
				"ws":       ws,
			})
		}
		for _, key := range []string{"nodes", "floating_nodes"} {
			for _, c := range pyx.L(n[key]) {
				if m, ok := c.(map[string]any); ok {
					walk(m, ws)
				}
			}
		}
	}
	if root, ok := tree.(map[string]any); ok {
		walk(root, nil)
	}
	sort.SliceStable(out, func(i, j int) bool { return intOf(out[i]["id"]) < intOf(out[j]["id"]) })
	list := make([]any, len(out))
	for i, w := range out {
		list[i] = w
	}
	return list
}

func sway(env Env, w map[string]any, cmd string, args ...any) {
	run(env, "swaymsg", fmt.Sprintf("[con_id=%d] ", intOf(w["id"]))+fmt.Sprintf(cmd, args...))
}

type swayRect struct{ x, y, w, h int64 }

func rectOf(v any) swayRect {
	m := pyx.M(v)
	return swayRect{intOf(m["x"]), intOf(m["y"]), intOf(m["width"]), intOf(m["height"])}
}

type swayEntry struct {
	tiled bool
	rect  swayRect
}

var (
	swayUnfilledMu sync.Mutex
	swayUnfilled   = map[int64]swayEntry{}
)

func swayFloat(env Env, title string, width, height int64, exact bool) bool {
	w := find(env, swayList, titleRE(title, exact), "title", exact)
	if w == nil || w["id"] == nil {
		return false
	}
	if width != 0 && height != 0 {
		sway(env, w, "floating enable, resize set %d px %d px, move position center", width, height)
	} else {
		sway(env, w, "floating enable, move position center")
	}
	return true
}

func swayResize(env Env, title string, width, height int64, exact bool) bool {
	w := newest(env, swayList, titleRE(title, exact))
	if w == nil || w["id"] == nil {
		return false
	}
	sway(env, w, "resize set %d px %d px", width, height)
	return true
}

// swayColumns: a tiled window's share of its workspace, in ppt.
var swayColumns = map[string]int{"half": 50, "two-thirds": 67, "full": 100}

func swayColumn(env Env, title, width string, exact bool) bool {
	w := find(env, swayList, titleRE(title, exact), "title", false)
	if w == nil || w["id"] == nil || pyx.Truthy(w["floating"]) {
		return false
	}
	sway(env, w, "resize set width %d ppt", swayColumns[width])
	return true
}

// swayToggleFill fills the workspace's usable area with the window (bars
// stay), and puts it back as it was: floating where it was, or tiled.
func swayToggleFill(env Env, title string, exact bool) (bool, bool) {
	matches, _ := windows(env, swayList, titleRE(title, exact), "title")
	if len(matches) == 0 || matches[len(matches)-1]["id"] == nil {
		return false, false
	}
	w := matches[len(matches)-1]
	id := intOf(w["id"])
	swayUnfilledMu.Lock()
	prev, had := swayUnfilled[id]
	delete(swayUnfilled, id)
	swayUnfilledMu.Unlock()
	if had {
		if prev.tiled {
			sway(env, w, "floating disable")
		} else {
			r := prev.rect
			sway(env, w, "resize set %d px %d px, move absolute position %d %d", r.w, r.h, r.x, r.y)
		}
		return true, false
	}
	ws := rectOf(w["ws"])
	if ws.w <= 0 || ws.h <= 0 {
		return false, false
	}
	tiled := !pyx.Truthy(w["floating"])
	swayUnfilledMu.Lock()
	swayUnfilled[id] = swayEntry{tiled, rectOf(w["rect"])}
	swayUnfilledMu.Unlock()
	cmd := "resize set %d px %d px, move absolute position %d %d, focus"
	if tiled {
		cmd = "floating enable, " + cmd
	}
	sway(env, w, cmd, ws.w, ws.h, ws.x, ws.y)
	return true, true
}

func swayFocus(env Env, title string, exact bool) map[string]any {
	res := func(found, was bool) map[string]any {
		return map[string]any{"by": "sway", "found": found, "wasFocused": was}
	}
	matches, _ := windows(env, swayList, titleRE(title, exact), "title")
	if len(matches) == 0 {
		return res(false, false)
	}
	w := matches[len(matches)-1]
	if pyx.Truthy(w["focused"]) {
		return res(true, true)
	}
	sway(env, w, "focus")
	return res(true, false)
}
