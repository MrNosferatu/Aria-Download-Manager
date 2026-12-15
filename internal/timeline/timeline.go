// Package timeline notes when each download was added and when it finished.
//
// aria2 reports neither, so the manager notes the first poll a GID appears in
// and the first poll it is seen in a final state, and stamps both onto every
// row as addedAt and finishedAt. The record is kept on disk; a GID unseen for
// a week is forgotten.
package timeline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/history"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// ForgetAfter: how long a GID may go unseen before its record is dropped.
const ForgetAfter = 7 * 86400

func isFinal(s any) bool { return s == "complete" || s == "error" || s == "removed" }

func allThere(row *state.Row) bool { return row.Total > 0 && row.Completed >= row.Total }

// Timeline is the record.
type Timeline struct {
	Path     string
	mu       sync.Mutex
	entries  map[string]map[string]any
	dirty    bool
	lastSave float64
}

// New loads it.
func New(path string) *Timeline {
	t := &Timeline{Path: path, entries: map[string]map[string]any{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		return t
	}
	var data any
	if history.Decode(raw, &data) != nil {
		return t
	}
	for gid, e := range pyx.M(pyx.M(data)["entries"]) {
		if m, ok := e.(map[string]any); ok && pyx.Truthy(m["added"]) {
			t.entries[gid] = m
		}
	}
	return t
}

// Save writes it (at most every 30s unless forced).
func (t *Timeline) Save(force bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.saveLocked(force)
}

func (t *Timeline) saveLocked(force bool) {
	if !t.dirty || (!force && state.Now()-t.lastSave < 30) {
		return
	}
	if os.MkdirAll(filepath.Dir(t.Path), 0o755) != nil {
		return
	}
	raw, err := json.Marshal(map[string]any{"entries": t.entries})
	if err != nil {
		return
	}
	tmp := strings.TrimSuffix(t.Path, filepath.Ext(t.Path)) + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) != nil || os.Rename(tmp, t.Path) != nil {
		return
	}
	t.dirty = false
	t.lastSave = state.Now()
}

func same(a, b any) bool {
	fa, oka := pyx.Float(a)
	fb, okb := pyx.Float(b)
	if oka && okb {
		return fa == fb
	}
	return a == b
}

// Observe stamps addedAt / finishedAt onto every row, recording new ones.
func (t *Timeline) Observe(snapshot map[string]any) {
	now := state.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for _, row := range state.Rows(snapshot) {
		gid := row.GID
		if gid == "" {
			continue
		}
		e := t.entries[gid]
		if e == nil {
			e = map[string]any{"added": now, "finished": nil}
			t.entries[gid] = e
			changed = true
		}
		final := isFinal(row.Status)
		// An engine that keeps its own times (qBittorrent) is believed.
		var addedOn, completedOn any
		if q := row.QBit; q != nil {
			if q.AddedOn != nil {
				addedOn = *q.AddedOn
			}
			if q.CompletedOn != nil {
				completedOn = *q.CompletedOn
			}
		}
		if pyx.Truthy(addedOn) && !same(e["added"], addedOn) {
			e["added"] = addedOn
			changed = true
		}
		if final && pyx.Truthy(completedOn) && !same(e["finished"], completedOn) {
			e["finished"] = completedOn
			changed = true
		} else if final && !pyx.Truthy(e["finished"]) {
			e["finished"] = now
			changed = true
		} else if !final && pyx.Truthy(e["finished"]) && !allThere(row) {
			// Downloading again under the same GID.
			e["finished"] = nil
			changed = true
		}
		e["seen"] = now
		row.AddedAt = state.Ptr(pyx.FloatOr(e["added"], now))
		row.FinishedAt = nil
		if f, ok := pyx.Float(e["finished"]); final && ok {
			row.FinishedAt = &f
		}
	}
	stale := false
	for gid, e := range t.entries {
		seen := now
		if v, ok := e["seen"]; ok {
			seen = pyx.FloatOr(v, now)
		}
		if now-seen > ForgetAfter {
			delete(t.entries, gid)
			stale = true
		}
	}
	t.dirty = true
	t.saveLocked(changed || stale)
}
