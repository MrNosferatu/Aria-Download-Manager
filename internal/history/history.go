// Package history is the persistent record of finished downloads.
//
// aria2's session file only stores unfinished downloads, and
// purgeDownloadResult erases finished ones, so the manager keeps its own
// record in a JSON file that survives restarts, crashes and purges. A
// finished torrent also keeps its file list and a magnet link (SetFiles).
package history

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// FinalStates are recorded.
var FinalStates = []string{"complete", "error", "removed"}

// detailKeys are kept from the recorded entry when a poll rewrites it.
var detailKeys = []string{"files", "magnet", "files_gid"}

// History is the record.
type History struct {
	cfg *config.Config

	mu        sync.Mutex
	entries   map[string]map[string]any
	order     []string // insertion order, for stable sorting
	dismissed map[string]float64
	dirty     bool
	lastSave  float64
	pending   map[string]bool
}

// New loads the record.
func New(cfg *config.Config) *History {
	h := &History{cfg: cfg, entries: map[string]map[string]any{}, dismissed: map[string]float64{}, pending: map[string]bool{}}
	h.load()
	return h
}

// Enabled is history.enabled.
func (h *History) Enabled() bool { return h.cfg.View().History.Enabled }

// Path of the JSON file.
func (h *History) Path() string {
	if p := h.cfg.View().History.File; p != "" {
		return config.Expand(p)
	}
	return config.Expand("~/.local/share/aria-download-manager/history.json")
}

func (h *History) maxEntries() int {
	return h.cfg.View().History.MaxEntries
}

func orZero(v any) any {
	if !pyx.Truthy(v) {
		return 0
	}
	return v
}

// Decode reads JSON with ints as int64 and other numbers as float64.
func Decode(raw []byte, v *any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	*v = plain(*v)
	return nil
}

func plain(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			x[k] = plain(item)
		}
	case []any:
		for i, item := range x {
			x[i] = plain(item)
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	}
	return v
}

func (h *History) put(key string, e map[string]any) {
	if _, ok := h.entries[key]; !ok {
		h.order = append(h.order, key)
	}
	h.entries[key] = e
}

func (h *History) drop(key string) {
	if _, ok := h.entries[key]; !ok {
		return
	}
	delete(h.entries, key)
	for i, k := range h.order {
		if k == key {
			h.order = append(h.order[:i:i], h.order[i+1:]...)
			break
		}
	}
}

func (h *History) load() {
	raw, err := os.ReadFile(h.Path())
	if err != nil {
		return
	}
	var data any
	if Decode(raw, &data) != nil {
		return
	}
	m := pyx.M(data)
	for _, item := range pyx.L(m["entries"]) {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		key := entry["key"]
		if !pyx.Truthy(key) {
			key = entry["gid"]
		}
		if !pyx.Truthy(key) {
			continue
		}
		k := pyx.Str(key)
		// Recorded before a magnet's metadata fetch was told apart.
		if strings.HasPrefix(pyx.StrOr(entry["name"], ""), state.MetadataPrefix) || strings.HasPrefix(k, state.MetadataPrefix) {
			h.dirty = true
			continue
		}
		h.put(k, entry)
	}
	for k, v := range pyx.M(m["dismissed"]) {
		h.dismissed[k] = pyx.FloatOr(orZero(v), 0)
	}
}

// sorted is the entries newest first (stable on insertion order).
func (h *History) sorted() []map[string]any {
	out := make([]map[string]any, 0, len(h.order))
	for _, k := range h.order {
		out = append(out, h.entries[k])
	}
	sort.SliceStable(out, func(i, j int) bool {
		return pyx.FloatOr(out[i]["finished_at"], 0) > pyx.FloatOr(out[j]["finished_at"], 0)
	})
	return out
}

// Save writes the file (coalesced to once per 5s unless forced).
func (h *History) Save(force bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.saveLocked(force)
}

func (h *History) saveLocked(force bool) {
	if !h.dirty {
		return
	}
	if !force && state.Now()-h.lastSave < 5.0 {
		return
	}
	path := h.Path()
	if os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	ordered := h.sorted()
	if max := h.maxEntries(); max > 0 && len(ordered) > max {
		ordered = ordered[:max]
		h.entries = map[string]map[string]any{}
		h.order = nil
		for _, e := range ordered {
			h.put(pyx.Str(e["key"]), e)
		}
	}
	if len(h.dismissed) > 5000 {
		type kv struct {
			k string
			v float64
		}
		all := make([]kv, 0, len(h.dismissed))
		for k, v := range h.dismissed {
			all = append(all, kv{k, v})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v })
		h.dismissed = map[string]float64{}
		for _, e := range all[:5000] {
			h.dismissed[e.k] = e.v
		}
	}
	raw, err := json.MarshalIndent(map[string]any{"entries": ordered, "dismissed": h.dismissed}, "", " ")
	if err != nil {
		return
	}
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) != nil {
		return
	}
	if os.Rename(tmp, path) != nil {
		return
	}
	h.dirty = false
	h.lastSave = state.Now()
}

func isFinal(s any) bool {
	for _, f := range FinalStates {
		if s == f {
			return true
		}
	}
	return false
}

func or(v any, def any) any {
	if !pyx.Truthy(v) {
		return def
	}
	return v
}

func get(m map[string]any, k string, def any) any {
	if v, ok := m[k]; ok {
		return v
	}
	return def
}

// Observe records any download that has reached a final state, keyed by path
// (or gid) so re-downloading the same file updates one row.
func (h *History) Observe(snapshot *state.Snapshot) {
	if !h.Enabled() {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range snapshot.Downloads {
		phone := d.Engine == state.EngineRemote
		// Of a phone's, what this computer sent and the phone finished.
		if d.IsMetadata || phone && (d.Job == nil || !d.Job.Mine || d.Status != state.StatusComplete) {
			continue
		}
		key := d.Path
		// A phone's has no path here until it is copied: one row either way.
		if key == "" || phone {
			key = d.GID
		}
		if key == "" {
			continue
		}
		if !isFinal(d.Status) {
			// Downloading this file again clears its tombstone.
			if _, ok := h.dismissed[key]; ok {
				delete(h.dismissed, key)
				h.dirty = true
			}
			continue
		}
		if _, ok := h.dismissed[key]; ok {
			continue
		}
		existing := h.entries[key]
		ex := existing
		if ex == nil {
			ex = map[string]any{}
		}
		now := state.Now()
		var completedOn, addedAt any
		if d.QBit != nil && d.QBit.CompletedOn != nil {
			completedOn = *d.QBit.CompletedOn
		}
		if d.AddedAt != nil {
			addedAt = *d.AddedAt
		}
		entry := map[string]any{
			"key":         key,
			"gid":         d.GID,
			"name":        d.Name,
			"status":      d.Status,
			"total":       d.Total,
			"completed":   d.Completed,
			"dir":         d.Dir,
			"path":        d.Path,
			"url":         d.FirstURI,
			"isTorrent":   d.IsTorrent,
			"infoHash":    d.InfoHash,
			"error":       or(d.Message(), ""),
			"finished_at": or(completedOn, or(ex["finished_at"], now)),
			"first_seen":  or(ex["first_seen"], now),
			"added_at":    or(addedAt, or(ex["added_at"], or(ex["first_seen"], now))),
		}
		if phone && d.Device != nil {
			entry["phone"] = d.Device.Name
		}
		for _, extra := range detailKeys {
			if v, ok := ex[extra]; ok {
				entry[extra] = v
			}
		}
		if pyx.Truthy(entry["isTorrent"]) && entry["status"] == "complete" && !equal(entry["files_gid"], entry["gid"]) {
			h.pending[key] = true
		}
		if existing == nil || !equalEntry(existing, entry) {
			h.put(key, entry)
			h.dirty = true
		}
	}
	h.saveLocked(false)
}

func equal(a, b any) bool { return equalEntry(map[string]any{"v": a}, map[string]any{"v": b}) }

func equalEntry(a, b map[string]any) bool {
	ra, err1 := json.Marshal(pyx.Normalize(pyx.DeepCopy(a)))
	rb, err2 := json.Marshal(pyx.Normalize(pyx.DeepCopy(b)))
	return err1 == nil && err2 == nil && bytes.Equal(ra, rb)
}

// PendingFiles are torrent entries whose file list is still to be fetched.
func (h *History) PendingFiles() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.pending))
	for k := range h.pending {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// DiscardPending forgets a pending file fetch.
func (h *History) DiscardPending(key string) { h.mu.Lock(); delete(h.pending, key); h.mu.Unlock() }

// SetFiles keeps a finished torrent's files and how to add it again.
func (h *History) SetFiles(key, gid string, files []any, magnet string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.pending, key)
	entry := h.entries[key]
	if entry == nil {
		return
	}
	kept := map[int64]any{}
	for _, f := range pyx.L(entry["files"]) {
		fm := pyx.M(f)
		if lvl, ok := fm["level"]; ok && lvl != nil {
			kept[pyx.IntOr(fm["index"], 0)] = lvl
		}
	}
	out := make([]any, 0, len(files))
	for i, raw := range files {
		f := pyx.M(raw)
		idx := pyx.IntOr(f["index"], 0)
		if idx == 0 {
			idx = int64(i + 1)
		}
		sel := "true"
		if v, ok := f["selected"]; ok {
			sel = pyx.Str(v)
		}
		row := map[string]any{
			"index":     idx,
			"path":      get(f, "path", ""),
			"length":    pyx.IntOr(orZero(f["length"]), 0),
			"completed": pyx.IntOr(orZero(f["completedLength"]), 0),
			"selected":  strings.ToLower(sel) == "true",
		}
		// A priority the engine reports (qBittorrent) wins; else the one a
		// fetch asked for is kept across the refetch.
		level := f["priority"]
		if level == nil {
			level = kept[idx]
		}
		if level != nil {
			row["level"] = pyx.IntOr(level, 0)
		}
		out = append(out, row)
	}
	entry["files"] = out
	if magnet != "" {
		entry["magnet"] = magnet
	}
	entry["files_gid"] = gid
	h.dirty = true
	h.saveLocked(false)
}

// SetLevels keeps the priorities a fetch asked for.
func (h *History) SetLevels(key string, levels map[int64]int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.getLocked(key)
	if entry == nil {
		return
	}
	for _, f := range pyx.L(entry["files"]) {
		fm := pyx.M(f)
		if lvl, ok := levels[pyx.IntOr(fm["index"], 0)]; ok {
			fm["level"] = lvl
		}
	}
	h.dirty = true
	h.saveLocked(false)
}

func exists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func fileExists(row map[string]any) any {
	p := pyx.S(row["path"])
	if p == "" {
		return nil
	}
	return exists(p)
}

// Detail is one entry with its files checked against the disk.
func (h *History) Detail(key string) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.getLocked(key)
	if entry == nil {
		return nil
	}
	out := pyx.DeepCopy(entry).(map[string]any)
	out["file_exists"] = fileExists(entry)
	files := []any{}
	for _, f := range pyx.L(out["files"]) {
		fm := pyx.M(f)
		fm["exists"] = exists(pyx.S(fm["path"]))
		files = append(files, fm)
	}
	out["files"] = files
	return out
}

// List is the newest entries first, each with file_exists checked now.
func (h *History) List(limit int, status string) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	rows := h.sorted()
	if status != "" {
		filtered := rows[:0:0]
		for _, r := range rows {
			if r["status"] == status {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
	}
	if limit < 1 {
		limit = 1
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		c := pyx.CopyShallow(r)
		c["file_exists"] = fileExists(r)
		out[i] = c
	}
	return out
}

func (h *History) getLocked(key string) map[string]any {
	if e := h.entries[key]; e != nil {
		return e
	}
	for _, k := range h.order {
		if e := h.entries[k]; pyx.Str(e["gid"]) == key {
			return e
		}
	}
	return nil
}

// Get is a copy of one entry by key or gid, or nil.
func (h *History) Get(key string) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.getLocked(key); e != nil {
		return pyx.DeepCopy(e).(map[string]any)
	}
	return nil
}

// Remove deletes an entry and remembers it so polling cannot bring it back.
func (h *History) Remove(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.getLocked(key)
	if entry == nil {
		return false
	}
	k := pyx.Str(entry["key"])
	h.drop(k)
	h.dismissed[k] = state.Now()
	h.dirty = true
	h.saveLocked(true)
	return true
}

// Clear drops every entry, remembering them.
func (h *History) Clear() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := len(h.entries)
	now := state.Now()
	for k := range h.entries {
		h.dismissed[k] = now
	}
	h.entries = map[string]map[string]any{}
	h.order = nil
	h.dirty = true
	h.saveLocked(true)
	return n
}

// Summary for the API.
func (h *History) Summary() map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	completed := 0
	var bytes int64
	for _, r := range h.entries {
		if r["status"] == "complete" {
			completed++
		}
		bytes += pyx.IntOr(orZero(r["completed"]), 0)
	}
	return map[string]any{"enabled": h.Enabled(), "count": len(h.entries), "completed": completed,
		"bytes": bytes, "dismissed": len(h.dismissed), "file": h.Path()}
}

var _ = time.Now
