package app_test

import (
	"fmt"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/qbt"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
	tk "github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/torrentkit"
)

func rnd(n int) []byte { b := make([]byte, n); _, _ = rand.Read(b); return b }

// TestQBittorrent runs a real qbittorrent-nox next to the fake aria2 and
// drives it through the socket the way the UIs do. Nothing needs the
// network: the torrents are made here, and their data is either already on
// disk or never arrives.
func TestQBittorrent(t *testing.T) {
	if _, err := exec.LookPath("qbittorrent-nox"); err != nil {
		t.Skip("qbittorrent-nox is not installed")
	}
	c := testkit.New(t)
	testkit.Isolate(t)
	tmp := t.TempDir()
	fake, err := fakearia2.Serve("s", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	downloads := filepath.Join(tmp, "downloads")
	_ = os.MkdirAll(filepath.Join(downloads, "have"), 0o755)

	// Data already on disk: qBittorrent checks it and is done.
	one, two := rnd(40_000), rnd(30_000)
	have, haveHash := tk.Make("have", tk.File{Path: "one.bin", Data: one}, tk.File{Path: "two.bin", Data: two})
	_ = os.WriteFile(filepath.Join(downloads, "have", "one.bin"), one, 0o644)
	_ = os.WriteFile(filepath.Join(downloads, "have", "two.bin"), two, 0o644)
	// Three files and no data anywhere: it waits for peers forever.
	want, wantHash := tk.Make("want", tk.File{Path: "a.bin", Data: rnd(20_000)}, tk.File{Path: "b.bin", Data: rnd(20_000)},
		tk.File{Path: "c.bin", Data: rnd(20_000)})
	// A third, served over HTTP as a .torrent link.
	linked, linkedHash := tk.Make("linked", tk.File{Path: "l.bin", Data: rnd(10_000)})
	webDir := filepath.Join(tmp, "web")
	_ = os.MkdirAll(webDir, 0o755)
	_ = os.WriteFile(filepath.Join(webDir, "linked.torrent"), linked, 0o644)
	_ = os.WriteFile(filepath.Join(webDir, "notreally.torrent"), []byte("<html>please log in</html>"), 0o644)
	files := http.FileServer(http.Dir(webDir))
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/pages/"): // a site answering a file link with a web page
			w.Header().Set("Content-Type", "text/html")
		case strings.HasSuffix(r.URL.Path, ".torrent"):
			w.Header().Set("Content-Type", "application/x-bittorrent")
		case strings.HasSuffix(r.URL.Path, ".php"):
			w.Header().Set("Content-Type", "application/x-httpd-php")
		}
		files.ServeHTTP(w, r)
	}))
	defer web.Close()

	cfgPath := filepath.Join(tmp, "config.yaml")
	cfg := base(tmp, fake, "s")
	testkit.M(cfg["aria2"])["options"] = map[string]any{"dir": downloads}
	cfg["history"] = map[string]any{"enabled": true, "file": filepath.Join(tmp, "history.json")}
	cfg["torrent"] = map[string]any{"engine": "auto", "download_only": true}
	cfg["qbittorrent"] = map[string]any{"port": testkit.FreePort(), "profile": filepath.Join(tmp, "qbt")}
	cfg["rules_enabled"] = false
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	pinRows(t, c, "qbittorrent", m)
	ctx := context.Background()
	call := func(method, path string, body any) (int, map[string]any) {
		st, b := m.Client.Call(method, path, body)
		return st, testkit.M(b)
	}
	wait := func(secs float64, pred func() bool) bool {
		return testkit.WaitFor(time.Duration(secs*float64(time.Second)), pred)
	}
	row := func(gid string) map[string]any { return m.Row(gid) }
	field := func(gid, k string) any { return row(gid)[k] }
	prefs := func() map[string]any { p, _ := m.App.QB.Client.Preferences(ctx); return p }
	prios := func(detail map[string]any, key string) string {
		var out []string
		for _, f := range testkit.L(detail["files"]) {
			out = append(out, testkit.S(testkit.M(f)[key]))
		}
		return strings.Join(out, ",")
	}
	b64 := base64.StdEncoding.EncodeToString

	c.Check("qBittorrent reported running in the snapshot", wait(30, func() bool {
		return testkit.M(m.Snapshot()["qbittorrent"])["running"] == true
	}), m.Snapshot()["qbittorrent"])
	qbPID := m.App.QB.Supervisor.PID()
	_, ping := call("GET", "/api/intake/ping", nil)
	c.Check("intake ping names the torrent engine", ping["torrentEngine"] == "qbittorrent", ping)

	// ---- a .torrent file
	st, body := call("POST", "/api/downloads/file", map[string]any{"data": b64(want), "filename": "want.torrent"})
	wantGID := qbt.GIDFor(wantHash)
	c.Must("a .torrent goes to qBittorrent", st == 200 && testkit.Dump(body["gids"]) == `["`+wantGID+`"]`, body)
	c.Check("its row shows up shaped like aria2's", wait(20, func() bool { return i64(field(wantGID, "numFiles")) == 3 }), row(wantGID))
	r := row(wantGID)
	c.Check("row fields", r["engine"] == "qbittorrent" && r["isTorrent"] == true && i64(r["total"]) == 60_000 &&
		(r["status"] == "active" || r["status"] == "waiting"), testkit.Dump(r))
	c.Check("download-only applies to new torrents", r["downloadOnly"] == true, testkit.Dump(r))

	// ---- per-file priorities
	st, body = call("POST", "/api/download/"+wantGID+"/files", map[string]any{"levels": map[string]any{"1": 0, "2": 3, "3": 2}})
	c.Check("file priorities accepted", st == 200, body)
	_, detail := call("GET", "/api/download/"+wantGID, nil)
	c.Check("detail reports real per-file priorities", prios(detail, "priority") == "0,3,2", detail["files"])
	c.Check("skipped file is deselected", prios(detail, "selected") == "false,true,true")
	c.Check("skipped bytes stop counting", wait(10, func() bool {
		n := i64(field(wantGID, "total"))
		return n >= 40_000 && n < 60_000
	}), row(wantGID))
	st, body = call("POST", "/api/download/"+wantGID+"/files", map[string]any{"levels": map[string]any{"1": 0, "2": 0, "3": 0}})
	_, detail = call("GET", "/api/download/"+wantGID, nil)
	c.Check("skipping every file is allowed: qBittorrent keeps what it has",
		st == 200 && prios(detail, "priority") == "0,0,0", body, detail["files"])
	call("POST", "/api/download/"+wantGID+"/select", map[string]any{"indices": []any{1, 3}})
	_, detail = call("GET", "/api/download/"+wantGID, nil)
	c.Check("plain selection maps to normal/skip", prios(detail, "priority") == "1,0,1", detail["files"])

	// ---- options
	st, body = call("POST", "/api/download/"+wantGID+"/options", map[string]any{"options": map[string]any{
		qbt.Sequential: "true", "max-download-limit": "1M", "download-only": "false"}})
	c.Check("per-torrent options applied", st == 200 && testkit.M(body["applied"])[qbt.Sequential] != nil, body)
	_, detail = call("GET", "/api/download/"+wantGID, nil)
	opts := testkit.M(detail["options"])
	c.Check("sequential download on", opts[qbt.Sequential] == "true", opts)
	c.Check("download limit set", opts["max-download-limit"] == "1048576", opts)
	c.Check("download-only switched off for this one", opts["download-only"] == "false", opts)
	st, body = call("POST", "/api/download/"+wantGID+"/options", map[string]any{"options": map[string]any{"split": "4"}})
	c.Check("aria2-only options are refused for a torrent", st == 400, body)

	// ---- pause / resume
	call("POST", "/api/download/"+wantGID+"/pause", nil)
	c.Check("paused", wait(10, func() bool { return field(wantGID, "status") == "paused" }), row(wantGID))
	call("POST", "/api/download/"+wantGID+"/resume", nil)
	c.Check("resumed", wait(10, func() bool { s := field(wantGID, "status"); return s == "active" || s == "waiting" }), row(wantGID))

	// ---- data already there: finishes, and download-only stops it
	call("POST", "/api/downloads/file", map[string]any{"data": b64(have), "filename": "have.torrent"})
	haveGID := qbt.GIDFor(haveHash)
	c.Check("complete torrent ends up complete, not seeding",
		wait(30, func() bool { return field(haveGID, "status") == "complete" }), row(haveGID))
	c.Check("its files are reported", field(haveGID, "fileExists") == true, row(haveGID))

	// ---- a finished torrent given more files starts again
	pa, pb := rnd(32768), rnd(32768)
	part, partHash := tk.Make("part", tk.File{Path: "a.bin", Data: pa}, tk.File{Path: "b.bin", Data: pb})
	_ = os.MkdirAll(filepath.Join(downloads, "part"), 0o755)
	_ = os.WriteFile(filepath.Join(downloads, "part", "a.bin"), pa, 0o644)
	call("POST", "/api/downloads/file", map[string]any{"data": b64(part), "paused": true})
	partGID := qbt.GIDFor(partHash)
	wait(10, func() bool { return row(partGID) != nil })
	call("POST", "/api/download/"+partGID+"/files", map[string]any{"levels": map[string]any{"1": 1, "2": 0}})
	call("POST", "/api/download/"+partGID+"/resume", nil)
	c.Check("the chosen part finishes", wait(30, func() bool { return field(partGID, "status") == "complete" }), row(partGID))
	st, _ = call("POST", "/api/download/"+partGID+"/files", map[string]any{"levels": map[string]any{"1": 1, "2": 1}})
	c.Check("choosing another file of a finished torrent downloads it",
		st == 200 && wait(10, func() bool { return field(partGID, "status") == "active" }), row(partGID))
	_, detail = call("GET", "/api/download/"+partGID, nil)
	c.Check("and the new priority stuck", prios(detail, "priority") == "1,1", detail["files"])

	// ---- magnets
	sum := sha1.Sum([]byte("nobody has this"))
	magnetHash := hex.EncodeToString(sum[:])
	st, body = call("POST", "/api/downloads", map[string]any{"uris": []any{"magnet:?xt=urn:btih:" + magnetHash + "&dn=ghost",
		"http://example.invalid/x.zip"}, "options": map[string]any{"pause-metadata": "true"}})
	gids := testkit.L(body["gids"])
	c.Must("magnet to qBittorrent, the rest to aria2", st == 200 && len(gids) == 2 &&
		gids[0] == qbt.GIDFor(magnetHash) && !qbt.IsGID(testkit.S(gids[1])), body)
	ghost := testkit.S(gids[0])
	c.Check("a magnet waiting on metadata is marked as such",
		wait(10, func() bool { return field(ghost, "isMetadata") == true }), row(ghost))
	_, body = call("POST", "/api/downloads", map[string]any{"uris": []any{"magnet:?xt=urn:btih:" + magnetHash}})
	c.Check("adding it twice gives the same torrent", testkit.Dump(body["gids"]) == `["`+ghost+`"]`, body)

	// ---- what the download dialog relies on
	_, body = call("POST", "/api/intake/add", map[string]any{"url": "magnet:?xt=urn:btih:" + magnetHash,
		"options": map[string]any{"pause-metadata": "true"}})
	c.Check("intake says when a torrent was already there", testkit.Dump(body["existing"]) == `["`+ghost+`"]`, body)
	_, body = call("POST", "/api/intake/probe", map[string]any{"url": web.URL + "/linked.torrent"})
	c.Check("probe spots a torrent link", body["kind"] == "torrent" && i64(body["size"]) == int64(len(linked)), body)
	_ = os.MkdirAll(filepath.Join(webDir, "pages"), 0o755)
	_ = os.WriteFile(filepath.Join(webDir, "pages", "driver.exe"), []byte("<!DOCTYPE html><html>verify you're human</html>"), 0o644)
	_, body = call("POST", "/api/intake/probe", map[string]any{"url": web.URL + "/pages/driver.exe"})
	c.Check("probe flags a file link that answers with a page, keeping the link's name",
		body["page"] == true && body["name"] == "driver.exe", body)
	_, body = call("POST", "/api/intake/probe", map[string]any{"url": web.URL + "/linked.torrent"})
	c.Check("a real file is not a page", body["page"] == false, body)
	_, body = call("POST", "/api/intake/probe", map[string]any{"url": "magnet:?xt=urn:btih:00&dn=Show"})
	c.Check("probe names a magnet", body["kind"] == "torrent" && body["name"] == "Show", body)
	st, body = call("POST", "/api/intake/probe", map[string]any{"url": "http://127.0.0.1:9/nothing.zip"})
	c.Check("an unreachable probe still answers", st == 200 && body["size"] == nil && body["name"] == "nothing.zip" &&
		testkit.Truthy(body["error"]), body)
	st, body = call("GET", "/api/folders?name=movie.mkv", nil)
	presets := testkit.L(body["presets"])
	c.Check("folders list the download folder first", st == 200 && len(presets) > 0 &&
		testkit.M(presets[0])["path"] == downloads && body["sorting"] == false, body)
	archives := false
	for _, p := range presets {
		archives = archives || testkit.M(p)["path"] == filepath.Join(downloads, "Archives")
	}
	c.Check("the folder for the file's type is suggested even with sorting off",
		body["suggested"] == filepath.Join(downloads, "Video") && archives, body)

	// ---- .torrent links from the browser
	st, body = call("POST", "/api/intake/add", map[string]any{"url": web.URL + "/linked.torrent", "cookie": "session=1",
		"referer": web.URL})
	c.Check("a .torrent link is fetched and handed to qBittorrent",
		st == 200 && testkit.Dump(body["gids"]) == `["`+qbt.GIDFor(linkedHash)+`"]`, body)
	named, _ := tk.Make("named", tk.File{Path: "n.bin", Data: []byte(strings.Repeat("n", 999))})
	_ = os.WriteFile(filepath.Join(webDir, "download.php"), named, 0o644)
	st, body = call("POST", "/api/intake/add", map[string]any{"url": web.URL + "/download.php", "filename": "named.torrent"})
	g := testkit.L(body["gids"])
	c.Check("a link the browser named .torrent goes to qBittorrent", st == 200 && len(g) == 1 && qbt.IsGID(testkit.S(g[0])), body)
	st, body = call("POST", "/api/intake/add", map[string]any{"url": web.URL + "/notreally.torrent"})
	g = testkit.L(body["gids"])
	c.Check("a 'torrent' link that is really a page stays with aria2", st == 200 && len(g) == 1 && !qbt.IsGID(testkit.S(g[0])), body)

	// ---- the global download-only switch reaches qBittorrent
	p := prefs()
	c.Check("download-only on: qBittorrent stops at ratio 0, uploads at the floor",
		p["max_ratio_enabled"] == true && pyx.FloatOr(p["max_ratio"], -1) == 0 && i64(p["up_limit"]) == qbt.UploadFloor, p["max_ratio"])
	st, _ = call("POST", "/api/global/options", map[string]any{"options": map[string]any{"download-only": "false",
		"max-overall-download-limit": "2M"}})
	p = prefs()
	c.Check("download-only off: seeding to the configured ratio, no upload cap",
		st == 200 && pyx.FloatOr(p["max_ratio"], -1) == 1.0 && i64(p["up_limit"]) == 0 && p["max_seeding_time_enabled"] != true, p["max_ratio"])
	c.Check("global download limit mirrored", i64(p["dl_limit"]) == 2*1024*1024, p["dl_limit"])

	// ---- slow mode caps qBittorrent too, and gives the limit back
	call("POST", "/api/global/options", map[string]any{"options": map[string]any{"slow-mode": "true", "slow-mode-limit": "512K"}})
	c.Check("slow mode caps qBittorrent's download", i64(prefs()["dl_limit"]) == 512*1024, prefs()["dl_limit"])
	call("POST", "/api/global/options", map[string]any{"options": map[string]any{"max-overall-download-limit": "3M"}})
	c.Check("a normal-limit edit while slow leaves qBittorrent slow", i64(prefs()["dl_limit"]) == 512*1024, prefs()["dl_limit"])
	call("POST", "/api/global/options", map[string]any{"options": map[string]any{"slow-mode": "false"}})
	c.Check("slow mode off: qBittorrent back on the normal limit", i64(prefs()["dl_limit"]) == 3*1024*1024, prefs()["dl_limit"])

	// ---- qBittorrent's own queue limits
	p = prefs()
	c.Check("queue limits applied at start (defaults 3/3/5, stalled ones count)",
		p["queueing_enabled"] == true && i64(p["max_active_downloads"]) == 3 && i64(p["max_active_uploads"]) == 3 &&
			i64(p["max_active_torrents"]) == 5 && p["dont_count_slow_torrents"] == false, p["max_active_downloads"])
	st, body = call("POST", "/api/global/options", map[string]any{"options": map[string]any{
		"torrent-max-active-downloads": "1", "torrent-max-active-seeding": "0", "torrent-max-active": "4"}})
	p = prefs()
	c.Check("queue limits set live, 0 = unlimited", st == 200 && i64(p["max_active_downloads"]) == 1 &&
		i64(p["max_active_uploads"]) == -1 && i64(p["max_active_torrents"]) == 4, body)
	leaked := false
	fake.With(func() {
		for k := range fake.GlobalOptions {
			leaked = leaked || strings.HasPrefix(k, "torrent-max-active")
		}
	})
	c.Check("queue limits never reach aria2", !leaked)
	raw, _ := os.ReadFile(cfgPath)
	var saved map[string]any
	_ = yaml.Unmarshal(raw, &saved)
	_, inAria2 := testkit.M(testkit.M(saved["aria2"])["options"])["torrent-max-active"]
	c.Check("queue limits saved under torrent:", i64(testkit.M(saved["torrent"])["max_active_downloads"]) == 1 && !inAria2,
		saved["torrent"])
	_, gopts := call("GET", "/api/global/options", nil)
	c.Check("queue limits shown with the global options",
		gopts["torrent-max-active-downloads"] == "1" && gopts["torrent-max-active-seeding"] == "0", gopts["torrent-max-active"])
	st, _ = call("POST", "/api/global/options", map[string]any{"options": map[string]any{"torrent-max-active": "x"}})
	c.Check("a bad queue limit is refused", st == 400, st)

	// ---- the session pause, and pause all by kind
	qbStatus := func() string {
		found, _ := m.App.QB.Client.Torrents(ctx, []string{strings.ToLower(wantHash)})
		if len(found) == 0 {
			return ""
		}
		return qbt.StatusOf(testkit.S(testkit.M(found[0])["state"]))
	}
	paused := func() bool { return qbStatus() == "paused" }
	notPaused := func() bool { s := qbStatus(); return s != "paused" && s != "" }
	before := field(wantGID, "status")
	st, body = call("POST", "/api/session/pause", nil)
	c.Check("session pause stops the torrent in qBittorrent", st == 200 && wait(10, paused), body)
	c.Check("its row keeps the status it had, held by the session", wait(10, func() bool {
		return testkit.Truthy(field(wantGID, "sessionHeld")) && field(wantGID, "status") == before
	}), row(wantGID))
	call("POST", "/api/global/pause-all?kind=direct", nil)
	time.Sleep(time.Second)
	c.Check("pausing direct links leaves a held torrent held", field(wantGID, "sessionHeld") == true, row(wantGID))
	st, body = call("POST", "/api/session/resume", nil)
	c.Check("session resume starts it again", st == 200 && wait(10, notPaused), body)
	call("POST", "/api/global/pause-all?kind=torrent", nil)
	c.Check("pause all torrents stops it", wait(10, paused))
	call("POST", "/api/global/resume-all?kind=torrent", nil)
	c.Check("resume all torrents starts it", wait(10, notPaused))

	// ---- removing
	inHistory := func(gid string) bool {
		_, h := call("GET", "/api/history?limit=500", nil)
		for _, e := range testkit.L(h["entries"]) {
			if testkit.M(e)["gid"] == gid {
				return true
			}
		}
		return false
	}
	c.Check("a finished torrent is in the finished list", wait(10, func() bool { return inHistory(haveGID) }))
	st, body = call("POST", "/api/downloads/bulk", map[string]any{"gids": []any{haveGID}, "action": "remove"})
	c.Check("bulk remove keeping the files", st == 200 && len(testkit.L(body["done"])) == 1 &&
		wait(10, func() bool { return row(haveGID) == nil }), body)
	time.Sleep(1500 * time.Millisecond)
	_, err = os.Stat(filepath.Join(downloads, "have", "one.bin"))
	c.Check("leaves the files on disk", err == nil, err)
	c.Check("and takes it off the finished list too", !inHistory(haveGID))
	call("POST", "/api/downloads/file", map[string]any{"data": b64(have), "filename": "have.torrent"})
	c.Check("added again, it is whole from the kept files",
		wait(30, func() bool { return testkit.Truthy(row(haveGID)) && fmt.Sprint(field(haveGID, "progress")) == "100" }), row(haveGID))
	st, _ = call("DELETE", "/api/download/"+haveGID+"?delete_files=true", nil)
	c.Check("removed with its files", st == 200 && wait(10, func() bool {
		_, err := os.Stat(filepath.Join(downloads, "have"))
		return err != nil
	}) && wait(10, func() bool { return row(haveGID) == nil }))
	time.Sleep(1500 * time.Millisecond)
	c.Check("and gone from the finished list, not left as File missing", !inHistory(haveGID))
	st, body = call("POST", "/api/downloads/bulk", map[string]any{"gids": []any{wantGID, ghost}, "action": "remove"})
	c.Check("bulk remove covers qBittorrent torrents", st == 200 && len(testkit.L(body["done"])) == 2, body)
	st, body = call("GET", "/api/download/qb-"+strings.Repeat("0", 40), nil)
	c.Check("unknown torrent is a 404", st == 404, body)

	m.Stop()
	c.Check("managed qbittorrent-nox stopped with the manager", qbPID > 0 &&
		wait(10, func() bool { return !aria2.Alive(qbPID) }), qbPID)
}
