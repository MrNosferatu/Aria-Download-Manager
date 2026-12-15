package routing

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/bencode"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func benc(v any) string {
	switch x := v.(type) {
	case int:
		return fmt.Sprintf("i%de", x)
	case string:
		return fmt.Sprintf("%d:%s", len(x), x)
	case []any:
		s := "l"
		for _, e := range x {
			s += benc(e)
		}
		return s + "e"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		s := "d"
		for _, k := range keys {
			s += benc(k) + benc(x[k])
		}
		return s + "e"
	}
	panic(v)
}

func router(t *testing.T, path, yaml string) *Router {
	t.Helper()
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, nil, func(string, string, map[string]any) {})
}

func TestRouting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routing.yaml")
	r := router(t, path, "aria2:\n  options:\n    dir: /dl\nrouting:\n  enabled: true\n")
	for name, want := range map[string]string{"pack.tar.gz": "archive", "song.FLAC": "music", "film.mkv": "video",
		"shot.jpeg": "image", "notes.xyz": "other"} {
		check(t, name+" is "+want, r.CategoryOf(name) == want, r.CategoryOf(name))
	}
	none := map[string]any{}
	got := r.Apply(map[string]any{}, []string{"https://host/path/film.mkv?token=abc"}, "")
	check(t, "a plain URL goes to its folder", got["dir"] == "/dl/Video", got)
	got = r.Apply(map[string]any{}, []string{"https://host/get?id=9"}, "")
	_, has := got["dir"]
	check(t, "a URL with no filename is left alone", !has, got)
	got = r.Apply(map[string]any{"out": "renamed.mp3"}, []string{"https://host/get?id=9"}, "")
	check(t, "the chosen output name decides", got["dir"] == "/dl/Music", got)
	check(t, "a link whose name says nothing is worth asking the server about",
		r.NeedsName("https://host/download?id=9", none) && !r.NeedsName("https://host/film.mkv", none) &&
			!r.NeedsName("magnet:?xt=urn:btih:abc", none) &&
			!r.NeedsName("https://host/download?id=9", map[string]any{"dir": "/elsewhere"}))

	off := router(t, filepath.Join(dir, "routing-off.yaml"), "aria2:\n  options:\n    dir: /dl\nrouting:\n  enabled: false\n")
	got = off.Apply(map[string]any{}, []string{"https://host/film.mkv"}, "")
	_, has = got["dir"]
	check(t, "sorting off leaves a link in the download folder", !has, got)
	got = off.Apply(map[string]any{"auto-route": "true"}, []string{"https://host/film.mkv"}, "")
	_, kept := got["auto-route"]
	check(t, "Auto · by type sorts it all the same, and is not passed to aria2", got["dir"] == "/dl/Video" && !kept, got)
	magnet := []string{"magnet:?xt=urn:btih:abc"}
	check(t, "and holds a magnet until its folder is known",
		off.WantsPausedMetadata(map[string]any{"auto-route": "true"}, magnet) && !off.WantsPausedMetadata(none, magnet))
	got = r.Apply(map[string]any{"dir": "/elsewhere"}, []string{"https://host/film.mkv"}, "")
	check(t, "a folder chosen by hand always wins", got["dir"] == "/elsewhere")
	got = r.Apply(map[string]any{}, magnet, "")
	_, has = got["dir"]
	check(t, "a magnet is left for its metadata", !has, got)
	check(t, "and the add holds it until then", r.WantsPausedMetadata(none, magnet))
	check(t, "but not when the folder was chosen", !r.WantsPausedMetadata(map[string]any{"dir": "/x"}, magnet))

	payload := []byte(benc(map[string]any{"info": map[string]any{"name": "pack", "piece length": 16384, "pieces": "",
		"files": []any{map[string]any{"length": 50, "path": []any{"readme.nfo"}},
			map[string]any{"length": 9000, "path": []any{"show", "ep1.mkv"}}}}}))
	check(t, "a torrent's file list is read", len(bencode.TorrentFiles(payload)) == 2)
	got = r.Apply(map[string]any{}, nil, base64.StdEncoding.EncodeToString(payload))
	check(t, "a torrent goes by its largest file", got["dir"] == "/dl/Video", got)
	got = r.Apply(map[string]any{}, nil, base64.StdEncoding.EncodeToString([]byte("not a torrent")))
	_, has = got["dir"]
	check(t, "an unreadable torrent does not break the add", !has, got)

	folders := map[string]string{}
	for k, v := range r.Folders() {
		folders[k] = fmt.Sprint(v)
	}
	folders["other"], folders["video"] = "Misc", "/mnt/films"
	exts := r.Extensions()
	exts["archive"] = []string{"zip", ".7Z "}
	on := true
	if err := r.Save(&on, folders, exts); err != nil {
		t.Fatal(err)
	}
	check(t, "a folder can be absolute", r.FolderFor("video", "") == "/mnt/films")
	check(t, "other can be given a folder too", r.FolderFor("other", "") == "/dl/Misc")
	re := router(t, filepath.Join(dir, "copy.yaml"), mustRead(t, path))
	check(t, "extensions are cleaned up when saved", slices.Equal(re.Extensions()["archive"], []string{"7z", "zip"}),
		re.Extensions()["archive"])
	check(t, "sorting is remembered", re.Enabled())
}

func mustRead(t *testing.T, path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
