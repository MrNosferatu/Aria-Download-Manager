// Package priorities runs per-file priority for torrents on top of aria2's
// plain file selection, as tiers: of the files wanted, only the
// highest-priority unfinished ones are selected; when those are done the next
// tier is added. Between tiers the torrent is told to keep seeding so aria2
// does not end it; once the last tier runs its real seeding options go back.
package priorities

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/history"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/limits"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/modes"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// Levels.
const (
	Skip    = 0
	Normal  = 1
	High    = 2
	Maximum = 3
)

// ForgetAfter: an entry unseen this long is dropped.
const ForgetAfter = 7 * 86400

func hold() map[string]any { return map[string]any{"seed-ratio": "0.0", "seed-time": modes.NoSeedTime} }

func same(a, b any) bool {
	fa, oka := pyx.Float(a)
	fb, okb := pyx.Float(b)
	if oka && okb {
		return fa == fb
	}
	return pyx.Str(a) == pyx.Str(b)
}

func idx(f map[string]any) int64 { return pyx.IntOr(f["index"], 0) }

func levelOf(levels map[string]any, f map[string]any) int64 {
	if v, ok := levels[pyx.Str(f["index"])]; ok {
		return pyx.IntOr(v, Normal)
	}
	return Normal
}

// Plan is which file indices to select now, and whether lower tiers wait.
func Plan(files []any, levels map[string]any) ([]int64, bool) {
	var wanted []map[string]any
	for _, raw := range files {
		f := pyx.M(raw)
		if levelOf(levels, f) > Skip {
			wanted = append(wanted, f)
		}
	}
	var unfinished []map[string]any
	for _, f := range wanted {
		if pyx.IntOr(f["completedLength"], 0) < pyx.IntOr(f["length"], 0) {
			unfinished = append(unfinished, f)
		}
	}
	sorted := func(fs []map[string]any) []int64 {
		out := make([]int64, 0, len(fs))
		for _, f := range fs {
			out = append(out, idx(f))
		}
		sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
		return out
	}
	if len(unfinished) == 0 {
		return sorted(wanted), false
	}
	tier := int64(-1)
	for _, f := range unfinished {
		if l := levelOf(levels, f); l > tier {
			tier = l
		}
	}
	var chosen []map[string]any
	for _, f := range wanted {
		if levelOf(levels, f) >= tier {
			chosen = append(chosen, f)
		}
	}
	waiting := false
	for _, f := range unfinished {
		if levelOf(levels, f) < tier {
			waiting = true
		}
	}
	return sorted(chosen), waiting
}

// FilePriorities is the store and the enforcer.
type FilePriorities struct {
	path         string
	rpc          *aria2.Client
	cfg          *config.Config
	downloadOnly *modes.DownloadOnly
	onEvent      func(level, msg string, extra map[string]any)

	mu      sync.Mutex
	entries map[string]map[string]any
	busy    map[string]bool
	dirty   bool
}

// New loads the store.
func New(path string, rpc *aria2.Client, cfg *config.Config, d *modes.DownloadOnly, onEvent func(string, string, map[string]any)) *FilePriorities {
	p := &FilePriorities{path: path, rpc: rpc, cfg: cfg, downloadOnly: d, onEvent: onEvent,
		entries: map[string]map[string]any{}, busy: map[string]bool{}}
	if raw, err := os.ReadFile(path); err == nil {
		var data any
		if history.Decode(raw, &data) == nil {
			for gid, e := range pyx.M(pyx.M(data)["entries"]) {
				if m, ok := e.(map[string]any); ok {
					if _, ok := m["levels"].(map[string]any); ok {
						p.entries[gid] = m
					}
				}
			}
		}
	}
	return p
}

func (p *FilePriorities) saveLocked() {
	if !p.dirty {
		return
	}
	if os.MkdirAll(filepath.Dir(p.path), 0o755) != nil {
		return
	}
	raw, err := json.Marshal(map[string]any{"entries": p.entries})
	if err != nil {
		return
	}
	tmp := strings.TrimSuffix(p.path, filepath.Ext(p.path)) + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil && os.Rename(tmp, p.path) == nil {
		p.dirty = false
	}
}

// Has a stored entry.
func (p *FilePriorities) Has(gid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.entries[gid]
	return ok
}

// Holding: is this torrent kept alive for a lower tier?
func (p *FilePriorities) Holding(gid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return pyx.Truthy(pyx.M(p.entries[gid])["waiting"])
}

// Levels is each file's level: stored, or read off aria2's selection.
func (p *FilePriorities) Levels(gid string, files []any) map[string]any {
	p.mu.Lock()
	stored := pyx.M(pyx.DeepCopy(pyx.M(p.entries[gid])["levels"]))
	p.mu.Unlock()
	out := map[string]any{}
	for _, raw := range files {
		f := pyx.M(raw)
		k := pyx.Str(f["index"])
		if len(stored) > 0 {
			v, ok := stored[k]
			if !ok {
				v = int64(Normal)
			}
			out[k] = pyx.IntOr(v, Normal)
		} else if f["selected"] == "true" {
			out[k] = int64(Normal)
		} else {
			out[k] = int64(Skip)
		}
	}
	return out
}

// DownloadOnlyFor is nil without an entry.
func (p *FilePriorities) DownloadOnlyFor(gid string) *bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[gid]
	if !ok {
		return nil
	}
	b := pyx.Truthy(e["download_only"])
	return &b
}

// Set stores the levels and enforces them.
func (p *FilePriorities) Set(ctx context.Context, gid string, levels map[string]int64) (map[string]any, error) {
	clean := map[string]any{}
	anyWanted := false
	for k, v := range levels {
		if v >= Skip && v <= Maximum {
			clean[k] = v
			if v > Skip {
				anyWanted = true
			}
		}
	}
	if !anyWanted {
		return nil, ErrNothingWanted
	}
	p.mu.Lock()
	_, ok := p.entries[gid]
	p.mu.Unlock()
	if !ok {
		options, err := p.rpc.GetOption(ctx, gid)
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		if _, ok := p.entries[gid]; !ok {
			p.entries[gid] = map[string]any{"download_only": p.downloadOnly.Enabled() || modes.IsDownloadOnly(options)}
		}
		p.mu.Unlock()
	}
	p.mu.Lock()
	e := p.entries[gid]
	e["levels"] = clean
	e["seen"] = state.Now()
	p.dirty = true
	p.saveLocked()
	p.mu.Unlock()
	return p.Enforce(ctx, gid)
}

// SetDownloadOnly for one torrent.
func (p *FilePriorities) SetDownloadOnly(ctx context.Context, gid string, enabled bool) error {
	p.mu.Lock()
	e, ok := p.entries[gid]
	if !ok {
		p.mu.Unlock()
		return errors.New("no file priorities for " + gid)
	}
	e["download_only"] = enabled
	p.dirty = true
	p.saveLocked()
	p.mu.Unlock()
	_, err := p.Enforce(ctx, gid)
	return err
}

func (p *FilePriorities) seedingOptions(entry map[string]any, waiting bool) map[string]any {
	dOnly := pyx.Truthy(entry["download_only"]) || p.downloadOnly.Enabled()
	if waiting {
		o := hold()
		if dOnly {
			o["max-upload-limit"] = limits.UploadFloor
		}
		return o
	}
	if dOnly {
		return modes.DownloadOnlyOptions()
	}
	configured := pyx.M(p.cfg.Get("aria2.options"))
	st, sr := modes.NoSeedTime, "1.0"
	if pyx.Truthy(configured["seed-time"]) {
		st = pyx.Str(configured["seed-time"])
	}
	if pyx.Truthy(configured["seed-ratio"]) {
		sr = pyx.Str(configured["seed-ratio"])
	}
	return map[string]any{"seed-time": st, "seed-ratio": sr}
}

// Enforce brings aria2's selection and seeding options in line with the plan.
func (p *FilePriorities) Enforce(ctx context.Context, gid string) (map[string]any, error) {
	p.mu.Lock()
	entry := p.entries[gid]
	var levels map[string]any
	if entry != nil {
		entry = pyx.CopyShallow(entry)
		levels = pyx.M(pyx.DeepCopy(entry["levels"]))
	}
	p.mu.Unlock()
	if entry == nil {
		return map[string]any{}, nil
	}
	res, err := p.rpc.Multicall(ctx, []aria2.MC{
		{Method: "aria2.getFiles", Params: []any{gid}},
		{Method: "aria2.getOption", Params: []any{gid}},
	})
	if err != nil {
		return nil, err
	}
	files := pyx.L(res[0])
	options := pyx.M(res[1])
	if len(files) < 2 {
		return map[string]any{}, nil // a magnet still fetching metadata has nothing to order
	}
	chosen, waiting := Plan(files, levels)
	change := map[string]any{}
	var current []int64
	for _, raw := range files {
		f := pyx.M(raw)
		if f["selected"] == "true" {
			current = append(current, idx(f))
		}
	}
	sort.Slice(current, func(i, j int) bool { return current[i] < current[j] })
	if !equalInts(chosen, current) {
		parts := make([]string, len(chosen))
		for i, c := range chosen {
			parts[i] = strconv.FormatInt(c, 10)
		}
		change["select-file"] = strings.Join(parts, ",")
	}
	for k, v := range p.seedingOptions(entry, waiting) {
		if !same(options[k], v) {
			change[k] = v
		}
	}
	p.mu.Lock()
	if live := p.entries[gid]; live != nil {
		if w, ok := live["waiting"].(bool); !ok || w != waiting {
			live["waiting"] = waiting
			p.dirty = true
		}
	}
	p.mu.Unlock()
	if len(change) > 0 {
		// One call: every change restarts a running torrent, and aria2
		// resumes from its control file.
		if _, err := p.rpc.ChangeOption(ctx, gid, change); err != nil {
			return nil, err
		}
		if sel, ok := change["select-file"]; ok {
			p.onEvent("info", "Files for "+gid+": now fetching "+pyx.Str(sel), map[string]any{"gid": gid})
		}
	}
	p.mu.Lock()
	p.saveLocked()
	p.mu.Unlock()
	return change, nil
}

func equalInts(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Observe each (aria2-only) snapshot.
func (p *FilePriorities) Observe(snapshot map[string]any) {
	now := state.Now()
	live := map[string]map[string]any{}
	for _, row := range state.Rows(snapshot) {
		live[pyx.Str(row["gid"])] = row
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for gid, entry := range p.entries {
		row := live[gid]
		if row == nil {
			seen := now
			if v, ok := entry["seen"]; ok {
				seen = pyx.FloatOr(v, now)
			}
			if now-seen > ForgetAfter {
				delete(p.entries, gid)
				p.dirty = true
			}
			continue
		}
		entry["seen"] = now
		st := row["status"]
		if st == "complete" || st == "error" || st == "removed" {
			if pyx.Truthy(entry["waiting"]) {
				entry["waiting"] = false
				p.dirty = true
			}
			continue
		}
		if st == "active" && !p.busy[gid] {
			p.busy[gid] = true
			go p.enforceQuietly(gid)
		}
	}
	p.saveLocked()
}

func (p *FilePriorities) enforceQuietly(gid string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*p.rpc.Timeout)
	defer cancel()
	if _, err := p.Enforce(ctx, gid); err != nil {
		p.onEvent("error", "File priorities for "+gid+": "+err.Error(), map[string]any{"gid": gid})
	}
	p.mu.Lock()
	delete(p.busy, gid)
	p.mu.Unlock()
}

// ErrNothingWanted: every file skipped (400 at the API).
var ErrNothingWanted = errors.New("pick at least one file to download")

// Forget drops a torrent's priorities (a plain selection replaced them).
func (p *FilePriorities) Forget(gid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.entries[gid]; ok {
		delete(p.entries, gid)
		p.dirty = true
	}
}
