package history

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func newHistory(t *testing.T, dir string) *History {
	t.Helper()
	path := filepath.Join(dir, "cfg.yaml")
	if _, err := os.Stat(path); err != nil {
		_ = os.WriteFile(path, []byte("history:\n  enabled: true\n  file: "+filepath.Join(dir, "history.json")+"\n"), 0o644)
	}
	cfg, err := config.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg)
}

func snap(rows ...any) *state.Snapshot {
	out := []*state.Row{}
	for _, r := range rows {
		if m, ok := r.(map[string]any); ok {
			r = state.FromMap(m)
		}
		out = append(out, r.(*state.Row))
	}
	return &state.Snapshot{Downloads: out}
}

func TestHistory(t *testing.T) {
	dir := t.TempDir()
	h := newHistory(t, dir)
	all := func() []map[string]any { return h.List(1000, "") }
	finished := snap(
		map[string]any{"gid": "g1", "status": "complete", "name": "a.bin", "path": "/dl/a.bin",
			"total": int64(10), "completed": int64(10), "firstUri": "http://x/a.bin"},
		map[string]any{"gid": "g2", "status": "error", "name": "b.bin", "path": "/dl/b.bin",
			"total": int64(10), "completed": int64(3), "errorMessage": "boom"},
	)
	h.Observe(finished)
	check(t, "finished downloads are recorded", len(all()) == 2)
	removed := h.Remove("/dl/a.bin")
	h.Observe(finished)
	check(t, "a removed entry stays removed across the next poll", removed && len(all()) == 1, all())
	h.Observe(finished)
	count := h.Clear()
	h.Observe(finished)
	check(t, "clear() removes everything", count >= 1)
	check(t, "cleared history stays empty across the next poll", len(all()) == 0, all())

	h.Observe(snap(map[string]any{"gid": "g3", "status": "active", "name": "a.bin", "path": "/dl/a.bin",
		"total": int64(10), "completed": int64(1)}))
	h.Observe(finished)
	found := false
	for _, e := range all() {
		found = found || e["path"] == "/dl/a.bin"
	}
	check(t, "re-downloading a dismissed file records it again", found, all())

	h.Save(true)
	again := newHistory(t, dir)
	d, _ := again.Summary()["dismissed"].(int)
	check(t, "tombstones persist across a restart", d >= 1, again.Summary())

	onDisk := filepath.Join(dir, "Pack")
	_ = os.MkdirAll(onDisk, 0o755)
	_ = os.WriteFile(filepath.Join(onDisk, "a.mkv"), []byte("x"), 0o644)
	torrent := map[string]any{"gid": "t1", "status": "complete", "name": "Pack", "path": onDisk, "dir": dir,
		"total": int64(30), "completed": int64(10), "isTorrent": true, "infoHash": "abc"}
	h.Observe(snap(torrent))
	check(t, "a finished torrent is queued for its file list", slices.Contains(h.PendingFiles(), onDisk))
	h.SetFiles(onDisk, "t1", []any{
		map[string]any{"index": "1", "path": filepath.Join(onDisk, "a.mkv"), "length": "10", "completedLength": "10", "selected": "true"},
		map[string]any{"index": "2", "path": filepath.Join(onDisk, "b.mkv"), "length": "20", "completedLength": "0", "selected": "false"},
	}, "magnet:?xt=urn:btih:abc")
	h.Observe(snap(torrent))
	entry := h.Detail(onDisk)
	files, _ := entry["files"].([]any)
	if files == nil {
		if fs, ok := entry["files"].([]map[string]any); ok {
			for _, f := range fs {
				files = append(files, f)
			}
		}
	}
	check(t, "its files and magnet survive the next poll's rewrite",
		len(files) == 2 && entry["magnet"] == "magnet:?xt=urn:btih:abc", entry)
	check(t, "and are not fetched again for the same run", !slices.Contains(h.PendingFiles(), onDisk))
	var exists []any
	for _, f := range files {
		exists = append(exists, f.(map[string]any)["exists"])
	}
	check(t, "the detail says which files are on disk", len(exists) == 2 && exists[0] == true && exists[1] == false, exists)
	torrent["gid"] = "t2"
	h.Observe(snap(torrent))
	packs := 0
	for _, e := range all() {
		if e["name"] == "Pack" {
			packs++
		}
	}
	check(t, "a later run of it (a fetch of skipped files) updates the same entry and refetches its list",
		slices.Contains(h.PendingFiles(), onDisk) && packs == 1)
}

func TestMetadataNotRecorded(t *testing.T) {
	h := newHistory(t, t.TempDir())
	meta := state.Normalize(map[string]any{
		"gid": "m1", "status": "complete", "totalLength": "12361", "completedLength": "12361",
		"infoHash": "abc", "followedBy": []any{"r1"},
		"bittorrent": map[string]any{"info": map[string]any{"name": "[METADATA]Some.Release.mkv"}},
		"files":      []any{map[string]any{"path": "[METADATA]Some.Release.mkv", "uris": []any{}}},
	})
	h.Observe(snap(meta))
	check(t, "history does not record it", len(h.List(1000, "")) == 0, h.List(1000, ""))
}
