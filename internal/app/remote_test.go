package app_test

import (
	"crypto/rand"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/relay"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/remote"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakeagent"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
)

func randomBytes(n int) []byte { b := make([]byte, n); _, _ = rand.Read(b); return b }

// fileServer serves /f/<name>; private* needs the session cookie; Range works.
func fileServer(files map[string][]byte) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/f/")
		data, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(name, "private") && r.Header.Get("Cookie") != "session=ok" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		start := 0
		if rng := r.Header.Get("Range"); rng != "" {
			start, _ = strconv.Atoi(strings.Split(strings.Split(rng, "=")[1], "-")[0])
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)-start))
		if start > 0 {
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = w.Write(data[start:])
	}))
}

func TestRemote(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	tmp := t.TempDir()
	files := map[string][]byte{"small.bin": randomBytes(300_000), "private.bin": randomBytes(120_000),
		"big.bin": randomBytes(3_000_000), "later.bin": randomBytes(50_000), "relayed.bin": randomBytes(70_000)}
	web := fileServer(files)
	defer web.Close()
	baseURL := web.URL + "/f"

	mb, err := relay.OpenMailbox(filepath.Join(tmp, "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	rl := relay.New(mb, relay.DefaultSettings())
	relaySrv := httptest.NewServer(rl.Handler())
	defer relaySrv.Close()
	defer rl.Shutdown()
	relayURL := relaySrv.URL + relay.Path

	agent := fakeagent.New(filepath.Join(tmp, "phone"), relayURL, "", "")
	if err := agent.Start(testkit.FreePort()); err != nil {
		t.Fatal(err)
	}
	defer agent.Stop()

	fake, err := fakearia2.Serve("s", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	cfgPath := filepath.Join(tmp, "config.yaml")
	cfg := base(tmp, fake, "s")
	cfg["poll_interval"] = 0.25
	testkit.M(cfg["aria2"])["options"] = map[string]any{"dir": filepath.Join(tmp, "downloads")}
	cfg["history"] = map[string]any{"file": filepath.Join(tmp, "history.json")}
	remote.PullEvery = 300 * time.Millisecond
	defer func() { remote.PullEvery = time.Minute }()
	cfg["rules_enabled"] = false
	cfg["remote"] = map[string]any{"copy_dir": filepath.Join(tmp, "copies")}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	defer m.Stop()
	pinRows(t, c, "remote", m)

	call := func(method, path string, body any) (int, map[string]any) {
		st, b := m.Client.Call(method, path, body)
		return st, testkit.M(b)
	}
	remoteState := func() map[string]any { return testkit.M(m.Snapshot()["remote"]) }
	row := func(gid string) map[string]any { return m.Row(gid) }
	field := func(gid, key string) any { return row(gid)[key] }
	rem := func(gid string) map[string]any { return testkit.M(field(gid, "remote")) }
	myID := func() string { return testkit.S(remoteState()["id"]) }
	devices := func() []any { return testkit.L(remoteState()["devices"]) }
	device := func() map[string]any {
		if d := devices(); len(d) > 0 {
			return testkit.M(d[0])
		}
		return map[string]any{}
	}
	wait := func(secs float64, pred func() bool) bool {
		return testkit.WaitFor(time.Duration(secs*float64(time.Second)), pred)
	}
	gidOf := func(body map[string]any) string { return testkit.S(testkit.L(body["gids"])[0]) }
	jobOf := func(gid string) map[string]any { return agent.Job(strings.TrimPrefix(gid, "rm-")) }

	// ---- pairing
	st, body := call("POST", "/api/remote/pair", map[string]any{"link": "adm-pair:1?pk=abc"})
	c.Check("a broken pairing link is refused", st == 400, body)
	st, body = call("POST", "/api/remote/pair", map[string]any{"link": agent.PairLink()})
	c.Check("pairing with the phone's link", st == 200 && testkit.M(body["device"])["paired"] == true, body)
	c.Check("the phone knows this computer now", agent.ManagerCount() == 1)
	c.Check("the device shows on the LAN", wait(10, func() bool { return device()["link"] == "lan" }), device())
	st, body = call("POST", "/api/remote/pair", map[string]any{"link": agent.PairLink()})
	c.Check("pairing twice is refused", st == 409, body)

	// ---- a download sent to the phone
	st, body = call("POST", "/api/intake/add", map[string]any{"url": baseURL + "/private.bin", "cookie": "session=ok",
		"referer": "https://site/page", "target": "phone", "source": "browser"})
	c.Must("the browser's download is sent to the phone", st == 200 && strings.HasPrefix(gidOf(body), "rm-"), body)
	gid := gidOf(body)
	c.Check("it shows as a row", wait(5, func() bool { return row(gid) != nil }))
	c.Check("and finishes on the phone with the browser's cookie",
		wait(15, func() bool { return field(gid, "status") == "complete" }), row(gid))
	job := agent.JobNamed("private.bin")
	got, _ := os.ReadFile(testkit.S(job["path"]))
	c.Check("the phone has the file", string(got) == string(files["private.bin"]))
	c.Check("headers went along", testkit.M(job["headers"])["Referer"] == "https://site/page", job["headers"])
	r := row(gid)
	c.Check("the row names the device and how it is reached",
		r["engine"] == "remote" && testkit.M(r["device"])["link"] == "lan" && i64(r["total"]) == 120_000, testkit.Dump(r))
	c.Check("on the LAN it is copied back here by itself",
		wait(10, func() bool { return testkit.Truthy(rem(gid)["copied"]) }), row(gid))
	copied := testkit.S(field(gid, "path"))
	got, _ = os.ReadFile(copied)
	c.Check("the copy is the same file", filepath.Dir(copied) == filepath.Join(tmp, "copies") &&
		string(got) == string(files["private.bin"]), copied)

	// ---- a torrent, some of its files, copied back as its folder
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20) + "&dn=Show"
	agent.Do(func() {
		agent.Torrents[magnet] = []fakeagent.File{{Path: "Show/s1/e1.mkv", Data: []byte(strings.Repeat("one", 5000))},
			{Path: "Show/s1/e2.mkv", Data: []byte(strings.Repeat("two", 5000))}, {Path: "Show/extras/x.txt", Data: []byte("skip me")}}
	})
	_ = os.MkdirAll(filepath.Join(tmp, "copies", "Show"), 0o755) // taken: the copy goes beside it
	st, body = call("POST", "/api/intake/add", map[string]any{"url": magnet, "target": "phone",
		"torrentFiles": []any{"Show/s1/e1.mkv", "Show/s1/e2.mkv"}})
	c.Check("a magnet goes to the phone", st == 200 && strings.HasPrefix(gidOf(body), "rm-"), body)
	tgid := gidOf(body)
	jobFiles := func(gid string) []string {
		var out []string
		for _, f := range testkit.L(jobOf(gid)["files"]) {
			out = append(out, testkit.S(testkit.M(f)["path"]))
		}
		return out
	}
	c.Check("as a torrent with the files chosen", wait(5, func() bool {
		return slices.Equal(jobFiles(tgid), []string{"Show/s1/e1.mkv", "Show/s1/e2.mkv"})
	}), jobOf(tgid))
	c.Check("its folder is copied back", wait(10, func() bool { return testkit.Truthy(rem(tgid)["copied"]) }), row(tgid))
	top := testkit.S(field(tgid, "path"))
	var inside []string
	_ = filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(top, p)
			inside = append(inside, rel)
		}
		return nil
	})
	sort.Strings(inside)
	e2, _ := os.ReadFile(filepath.Join(top, "s1/e2.mkv"))
	c.Check("beside the folder already there, with only the chosen files",
		top == filepath.Join(tmp, "copies", "Show (1)") && slices.Equal(inside, []string{"s1/e1.mkv", "s1/e2.mkv"}) &&
			string(e2) == strings.Repeat("two", 5000), top, inside)
	c.Check("the row counts the files", i64(field(tgid, "numFiles")) == 2 && rem(tgid)["kind"] == "torrent")

	// ---- a phone app from before torrents: told here, not failed there
	agent.Do(func() { agent.Features = []string{"jobs", "copy"} })
	agent.Hello()
	time.Sleep(1500 * time.Millisecond)
	st, body = call("POST", "/api/intake/add", map[string]any{"url": "magnet:?xt=urn:btih:" + strings.Repeat("ef", 20),
		"target": device()["id"]})
	c.Check("an old phone app is told it is too old for torrents", st == 409 && strings.Contains(testkit.Dump(body), "too old"),
		st, body)
	agent.Do(func() { agent.Features = []string{"jobs", "copy", "torrent"} })
	agent.Hello()
	time.Sleep(1500 * time.Millisecond)

	// ---- "Send downloads to" the phone: the manager routes what nothing chose
	st, body = call("POST", "/api/remote/settings", map[string]any{"send_to": device()["id"]})
	c.Check("send_to is saved", st == 200 && body["send_to"] == device()["id"], body)
	magnet2 := "magnet:?xt=urn:btih:" + strings.Repeat("cd", 20) + "&dn=Clip"
	agent.Do(func() {
		agent.Torrents[magnet2] = []fakeagent.File{{Path: "Clip.mkv", Data: []byte(strings.Repeat("clip", 1000))}}
	})
	st, body = call("POST", "/api/intake/add", map[string]any{"url": magnet2, "dir": "/home/you/Downloads",
		"cookie": "", "referer": "https://site/", "source": "site"})
	c.Check("a captured magnet goes to the phone by itself", st == 200 && strings.HasPrefix(gidOf(body), "rm-"), body)
	clip := gidOf(body)
	c.Check("…all of it", wait(5, func() bool { return slices.Equal(jobFiles(clip), []string{"Clip.mkv"}) }))
	st, body = call("POST", "/api/downloads", map[string]any{"url": baseURL + "/small.bin"})
	c.Check("so does one added in the manager", st == 200 && strings.HasPrefix(gidOf(body), "rm-"), body)
	st, body = call("POST", "/api/intake/add", map[string]any{"url": baseURL + "/small.bin", "target": "local"})
	c.Check("\"local\" (the dialog's This computer) stays here", st == 200 && !strings.HasPrefix(gidOf(body), "rm-"), body)
	call("POST", "/api/remote/settings", map[string]any{"send_to": "nosuchphone"})
	st, body = call("POST", "/api/intake/add", map[string]any{"url": baseURL + "/small.bin"})
	c.Check("a phone no longer paired does not swallow downloads",
		st == 200 && !strings.HasPrefix(gidOf(body), "rm-") && m.Logged("not paired"), body)
	call("POST", "/api/remote/settings", map[string]any{"send_to": ""})

	// ---- pause, resume, remove
	agent.Do(func() { agent.Delay = 50 * time.Millisecond })
	_, body = call("POST", "/api/downloads", map[string]any{"url": baseURL + "/big.bin", "target": "phone"})
	big := gidOf(body)
	c.Check("a long one starts", wait(10, func() bool { return field(big, "status") == "active" }))
	c.Check("progress arrives", wait(10, func() bool { return i64(field(big, "completed")) > 0 }))
	c.Check("the total speed counts the phone's downloads", wait(10, func() bool {
		snap := m.Snapshot()
		phone := false
		var sum int64
		for _, d := range testkit.L(snap["downloads"]) {
			if r := testkit.M(d); r["status"] == "active" {
				sum += i64(r["speed"])
				phone = phone || r["gid"] == big && i64(r["speed"]) > 0
			}
		}
		return phone && i64(testkit.M(snap["global"])["downloadSpeed"]) == sum
	}), m.Snapshot()["global"])
	st, _ = call("POST", "/api/download/"+big+"/pause", nil)
	c.Check("pause from the desktop", st == 200 && wait(10, func() bool { return field(big, "status") == "paused" }), row(big))
	agent.Do(func() { agent.Delay = 0 })
	call("POST", "/api/download/"+big+"/resume", nil)
	c.Check("resume from the desktop finishes it", wait(20, func() bool { return field(big, "status") == "complete" }), row(big))
	bigJob := jobOf(big)
	got, _ = os.ReadFile(testkit.S(bigJob["path"]))
	c.Check("resumed, not restarted: the file is whole", string(got) == string(files["big.bin"]))
	st, _ = call("DELETE", "/api/download/"+big+"?delete_files=true", nil)
	c.Check("remove with its file", st == 200 && wait(10, func() bool { return row(big) == nil && jobOf(big) == nil }))
	_, statErr := os.Stat(testkit.S(bigJob["path"]))
	c.Check("the file on the phone is gone", statErr != nil)
	st, _ = call("POST", "/api/download/"+gid+"/options", map[string]any{"options": map[string]any{"split": "2"}})
	c.Check("aria2-only actions are refused for the phone", st == 400)

	// ---- a refused link, then a fresh one
	_, body = call("POST", "/api/intake/add", map[string]any{"url": baseURL + "/private.bin", "target": "phone",
		"filename": "again.bin"})
	denied := gidOf(body)
	c.Check("the site refusing the phone shows as an error",
		wait(10, func() bool { return field(denied, "errorCode") == "http_403" }), row(denied))
	st, _ = call("POST", "/api/download/"+denied+"/refresh", map[string]any{"url": baseURL + "/private.bin", "cookie": "session=ok"})
	c.Check("a fresh link with cookies gets it done",
		st == 200 && wait(10, func() bool { return field(denied, "status") == "complete" }), row(denied))

	// ---- off the LAN: through the relay
	agent.StopLAN()
	c.Check("the link falls back to the relay", wait(10, func() bool { return device()["link"] == "relay" }), device())
	_, body = call("POST", "/api/intake/add", map[string]any{"url": baseURL + "/relayed.bin", "target": "phone"})
	relayed := gidOf(body)
	c.Check("a download goes through the relay",
		wait(15, func() bool { return field(relayed, "status") == "complete" }), row(relayed))
	c.Check("and arrived that way", agent.Got("job.add", "relay"))
	c.Check("it is not copied back over the relay", !testkit.Truthy(rem(relayed)["copied"]))
	st, body = call("POST", "/api/download/"+relayed+"/copy", nil)
	c.Check("copying back on request is refused away from the LAN", st == 409, body)

	// ---- phone offline: stored on the relay
	agent.GoOffline()
	c.Check("the phone shows as unreachable (mail waits on the relay)",
		wait(10, func() bool { return device()["link"] == "mailbox" }), device())
	_, body = call("POST", "/api/intake/add", map[string]any{"url": baseURL + "/later.bin", "target": "phone"})
	later := gidOf(body)
	time.Sleep(500 * time.Millisecond)
	c.Check("it waits as queued", rem(later)["stage"] == "queued" && field(later, "status") == "waiting", row(later))
	_ = agent.GoOnline(false)
	c.Check("the phone picks it up when it comes back, and finishes it",
		wait(15, func() bool { return field(later, "status") == "complete" }), row(later))
	agent.Do(func() { agent.Port = testkit.FreePort() })
	if err := agent.StartLAN(); err != nil {
		t.Fatal(err)
	}
	agent.Hello()
	c.Check("back on the LAN, the link switches back", wait(10, func() bool { return device()["link"] == "lan" }), device())
	c.Check("and what finished meanwhile is copied back", wait(10, func() bool {
		return testkit.Truthy(rem(later)["copied"]) && testkit.Truthy(rem(relayed)["copied"])
	}), row(later), row(relayed))

	// ---- the phone's other desktops' downloads are shown too
	other := remote.GenerateIdentity() // a second desktop
	theirs := strings.Repeat("feed", 8)
	agent.Do(func() {
		ch, _ := remote.NewChannel(agent.Me, other.PK)
		agent.Managers[other.ID] = ch
		agent.Jobs[theirs] = map[string]any{"job_id": theirs, "added_by": other.ID, "name": "theirs.iso",
			"url": "https://x/theirs.iso", "headers": map[string]any{}, "folder": "",
			"path": filepath.Join(tmp, "phone", "theirs.iso"), "status": "paused", "error": nil, "total": 10, "done": 5}
		agent.State(agent.Jobs[theirs])
	})
	c.Check("a download another desktop sent is listed", wait(5, func() bool { return row("rm-"+theirs) != nil }))
	c.Check("marked as not ours", rem("rm-" + theirs)["mine"] == false)

	// ---- settings
	st, body = call("POST", "/api/remote/settings", map[string]any{"auto_copy": false, "folder": "ADM"})
	c.Check("settings are saved", st == 200 && body["auto_copy"] == false && body["folder"] == "ADM" &&
		wait(5, func() bool { return remoteState()["autoCopy"] == false }), body)
	st, _ = call("POST", "/api/remote/settings", map[string]any{"auto_copy": "yes"})
	c.Check("a bad setting is refused", st == 400)
	_, body = call("POST", "/api/downloads", map[string]any{"url": baseURL + "/small.bin", "target": "phone"})
	small := gidOf(body)
	c.Check("the phone folder setting is used", wait(10, func() bool { return field(small, "status") == "complete" }) &&
		jobOf(small)["folder"] == "ADM", row(small))
	time.Sleep(500 * time.Millisecond)
	c.Check("with auto copy off, nothing comes back by itself", !testkit.Truthy(rem(small)["copied"]))
	st, _ = call("POST", "/api/download/"+small+"/copy", nil)
	c.Check("copy on request", st == 200 && wait(10, func() bool { return testkit.Truthy(rem(small)["copied"]) }))

	// ---- deleted from the phone once copied here
	phoneCopy := func(name string) (gid, onPhone string) {
		_, b := call("POST", "/api/intake/add", map[string]any{"url": baseURL + "/small.bin", "target": "phone", "filename": name})
		gid = gidOf(b)
		c.Check(name+" finishes on the phone", wait(10, func() bool { return field(gid, "status") == "complete" }), row(gid))
		return gid, testkit.S(jobOf(gid)["path"])
	}
	gone := func(gid, onPhone string) bool {
		_, err := os.Stat(onPhone)
		return row(gid) == nil && jobOf(gid) == nil && os.IsNotExist(err)
	}
	here := func(name string) bool {
		got, _ := os.ReadFile(filepath.Join(tmp, "copies", name))
		return string(got) == string(files["small.bin"])
	}
	st, body = call("POST", "/api/remote/settings", map[string]any{"delete_after_copy": true})
	c.Check("delete after copy is saved", st == 200 && body["delete_after_copy"] == true, body)
	dg, dp := phoneCopy("once.bin")
	time.Sleep(500 * time.Millisecond)
	_, statErr = os.Stat(dp)
	c.Check("not copied yet: it stays on the phone", statErr == nil && row(dg) != nil)
	agent.Do(func() { agent.DeleteAfterCopy = true }) // the phone's own switch too: no complaint
	call("POST", "/api/download/"+dg+"/copy", nil)
	c.Check("once copied it is deleted from the phone", wait(10, func() bool { return gone(dg, dp) }), row(dg), jobOf(dg))
	c.Check("and is here, whole", here("once.bin"))
	agent.Do(func() { agent.DeleteAfterCopy = false })
	dg, dp = phoneCopy("blocked.bin")
	_ = os.Chmod(filepath.Join(tmp, "copies"), 0o555)
	call("POST", "/api/download/"+dg+"/copy", nil)
	time.Sleep(time.Second)
	_ = os.Chmod(filepath.Join(tmp, "copies"), 0o755)
	_, statErr = os.Stat(dp)
	c.Check("a copy that could not be written deletes nothing", statErr == nil && row(dg) != nil)

	call("POST", "/api/remote/settings", map[string]any{"delete_after_copy": false})
	st, body = call("POST", "/api/rules", map[string]any{"enabled": true, "rules": []any{map[string]any{"name": "free the phone",
		"enabled": true, "when": map[string]any{"event": "copied", "name_matches": "^act"}, "action": "delete_from_phone"}}})
	c.Check("the same as an action", st == 200, body)
	dg, dp = phoneCopy("act.bin")
	kg, kp := phoneCopy("keep.bin")
	call("POST", "/api/download/"+kg+"/copy", nil)
	call("POST", "/api/download/"+dg+"/copy", nil)
	c.Check("the action deletes what it matches", wait(10, func() bool { return gone(dg, dp) }) && here("act.bin"), row(dg))
	c.Check("and leaves the rest", wait(10, func() bool { return testkit.Truthy(rem(kg)["copied"]) }) && !gone(kg, kp) && here("keep.bin"))
	c.Check("the log says so", m.Logged("[free the phone] deleted from the phone: act.bin"))
	call("POST", "/api/rules", map[string]any{"enabled": false, "rules": []any{}})

	// ---- pulling what is not on this computer
	keep := filepath.Join(tmp, "copies", "keep.bin")
	hand := strings.Repeat("h", 300_000) // the size of small.bin
	hg, _ := phoneCopy("hand.bin")
	_ = os.WriteFile(filepath.Join(tmp, "copies", "hand.bin"), []byte(hand), 0o644)
	_ = os.Remove(keep)
	_ = os.Remove(filepath.Join(top, "s1/e2.mkv"))
	e1 := filepath.Join(top, "s1/e1.mkv")
	before, _ := os.Stat(e1)
	time.Sleep(time.Second)
	c.Check("with the background check off, nothing comes back", !here("keep.bin") && !testkit.Truthy(rem(hg)["copied"]))
	st, body = call("POST", "/api/remote/settings", map[string]any{"pull_missing": true})
	c.Check("the background check is turned on", st == 200 && body["pull_missing"] == true, body)
	c.Check("a deleted file comes back by itself", wait(10, func() bool { return here("keep.bin") }))
	c.Check("a torrent's missing one goes back in its folder", wait(10, func() bool {
		got, _ := os.ReadFile(filepath.Join(top, "s1/e2.mkv"))
		return string(got) == strings.Repeat("two", 5000)
	}))
	after, err := os.Stat(e1)
	c.Check("and the one there is not copied again", err == nil && os.SameFile(before, after) && before.ModTime().Equal(after.ModTime()))
	c.Check("one brought over by other means counts as here",
		wait(5, func() bool { return testkit.Truthy(rem(hg)["copied"]) }))
	time.Sleep(time.Second)
	_, statErr = os.Stat(filepath.Join(tmp, "copies", "hand (1).bin"))
	got, _ = os.ReadFile(filepath.Join(tmp, "copies", "hand.bin"))
	c.Check("and is left alone", os.IsNotExist(statErr) && string(got) == hand)
	extras, _ := filepath.Glob(filepath.Join(tmp, "copies", "keep*"))
	c.Check("what is here is not copied over and over", len(extras) == 1, extras)

	// No folder of its own set: where the same download would go here.
	call("POST", "/api/remote/settings", map[string]any{"copy_dir": ""})
	st, body = call("POST", "/api/routing", map[string]any{"enabled": true})
	c.Check("sorting is on", st == 200, body)
	_ = os.RemoveAll(top)
	_ = os.Remove(keep)
	sorted := filepath.Join(tmp, "downloads", "Video", "Show", "s1")
	c.Check("a pulled video goes to the Video folder, as a normal download", wait(10, func() bool {
		a, _ := os.ReadFile(filepath.Join(sorted, "e1.mkv"))
		b, _ := os.ReadFile(filepath.Join(sorted, "e2.mkv"))
		return string(a) == strings.Repeat("one", 5000) && string(b) == strings.Repeat("two", 5000)
	}), row(tgid))
	c.Check("and a plain file to the download folder", wait(10, func() bool {
		got, _ := os.ReadFile(filepath.Join(tmp, "downloads", "keep.bin"))
		return string(got) == string(files["small.bin"])
	}))

	// The link drops mid-copy: it goes on when the phone is back.
	agent.Do(func() { agent.DropGets = 1 })
	_ = os.Remove(filepath.Join(tmp, "downloads", "keep.bin"))
	c.Check("a copy that gets nothing is waiting", wait(5, func() bool { return testkit.Truthy(rem(kg)["copying"]) }))
	agent.StopLAN()
	c.Check("the phone leaves the network", wait(10, func() bool { return device()["link"] != "lan" }))
	agent.Do(func() { agent.Port = testkit.FreePort() })
	if err := agent.StartLAN(); err != nil {
		t.Fatal(err)
	}
	agent.Hello()
	c.Check("back, the copy finishes by itself", wait(20, func() bool {
		got, _ := os.ReadFile(filepath.Join(tmp, "downloads", "keep.bin"))
		return string(got) == string(files["small.bin"]) && !testkit.Truthy(rem(kg)["copying"])
	}), row(kg))
	call("POST", "/api/routing", map[string]any{"enabled": false})
	call("POST", "/api/remote/settings", map[string]any{"pull_missing": false, "copy_dir": filepath.Join(tmp, "copies")})

	// ---- the list keeps what the phone finished, and says so
	call("POST", "/api/remote/settings", map[string]any{"delete_after_copy": true})
	record := func(gid string) map[string]any {
		_, b := call("GET", "/api/history?limit=300", nil)
		for _, e := range testkit.L(b["entries"]) {
			if testkit.M(e)["gid"] == gid {
				return testkit.M(e)
			}
		}
		return nil
	}
	lg, lp := phoneCopy("listed.bin")
	c.Check("a download done on the phone is recorded as that", wait(5, func() bool {
		r := record(lg)
		return r["phone"] == "Test phone" && r["status"] == "complete" && r["path"] == ""
	}), record(lg))
	call("POST", "/api/download/"+lg+"/copy", nil)
	c.Check("deleted from the phone, it stays listed with its file here", wait(10, func() bool { return gone(lg, lp) }) &&
		record(lg)["phone"] == "Test phone" && record(lg)["path"] == filepath.Join(tmp, "copies", "listed.bin") &&
		record(lg)["file_exists"] == true, record(lg))
	call("POST", "/api/remote/settings", map[string]any{"delete_after_copy": false})
	call("DELETE", "/api/download/"+kg+"?delete_files=true", nil)
	c.Check("one removed by hand is forgotten", wait(5, func() bool { return row(kg) == nil }) && record(kg) == nil, record(kg))

	// ---- pairing from a QR code the computer shows
	saved := remote.LanAddresses
	remote.LanAddresses = func() []string { return []string{"127.0.0.1"} } // the test's only network
	defer func() { remote.LanAddresses = saved }()
	st, shown := call("POST", "/api/remote/join", nil)
	c.Check("a QR code to scan", st == 200 && shown["state"] == "waiting" &&
		strings.HasPrefix(testkit.S(shown["link"]), "adm-join:1?") && strings.HasPrefix(testkit.S(shown["svg"]), "<svg"))
	c.Check("it names a way in over the LAN and the relay (a paired phone's)",
		testkit.Truthy(shown["lan"]) && testkit.Truthy(shown["relay"]), shown["lan"], shown["relay"])
	stranger := fakeagent.New(filepath.Join(tmp, "phone-x"), "", "", "")
	_ = stranger.Start(testkit.FreePort())
	bad := strings.Replace(testkit.S(shown["link"]), "secret=", "secret=x", 1)
	c.Check("a wrong secret is refused", stranger.Join(bad, "lan") == 403)
	stranger.Stop()

	second := fakeagent.New(filepath.Join(tmp, "phone2"), relayURL, "", "Second phone")
	_ = second.Start(testkit.FreePort())
	defer second.Stop()
	c.Check("the phone hands its link over the LAN", second.Join(testkit.S(shown["link"]), "lan") == 200)
	joinState := func() map[string]any { _, b := call("GET", "/api/remote/join", nil); return b }
	paired := func() bool { return joinState()["state"] == "paired" }
	c.Check("and is paired, accepting on its own", wait(15, paired), joinState())
	c.Check("the second phone knows this computer", second.HasManager(myID()))
	c.Check("the QR code is single use, and the listener is gone once paired",
		second.Join(testkit.S(shown["link"]), "lan") == 0)

	third := fakeagent.New(filepath.Join(tmp, "phone3"), relayURL, "", "Third phone")
	_ = third.Start(testkit.FreePort())
	defer third.Stop()
	time.Sleep(500 * time.Millisecond) // on the relay
	_, shown = call("POST", "/api/remote/join", nil)
	third.Join(testkit.S(shown["link"]), "relay")
	c.Check("over the relay too (pair.offer)", wait(15, paired), joinState())
	names := func() []string {
		var out []string
		for _, d := range devices() {
			out = append(out, testkit.S(testkit.M(d)["name"]))
		}
		sort.Strings(out)
		return out
	}
	c.Check("three phones listed", wait(5, func() bool { return len(names()) == 3 }), names())
	c.Check("one relay connection for all of them", i64(remoteState()["relays"]) == 1, remoteState()["relays"])
	second.StopLAN()
	third.StopLAN()
	linkOf := func(name string) any {
		for _, d := range devices() {
			if testkit.M(d)["name"] == name {
				return testkit.M(d)["link"]
			}
		}
		return nil
	}
	bothRelay := func() bool { return linkOf("Second phone") == "relay" && linkOf("Third phone") == "relay" }
	c.Check("both newer phones reachable through the one relay connection, steadily",
		wait(15, bothRelay) && !wait(4, func() bool { return !bothRelay() }), linkOf("Second phone"), linkOf("Third phone"))
	st, body = call("POST", "/api/downloads", map[string]any{"url": baseURL + "/small.bin", "target": third.Me.ID})
	c.Check("a download reaches a phone through the shared relay connection",
		st == 200 && wait(15, func() bool { return field(gidOf(body), "status") == "complete" }), body)
	call("POST", "/api/remote/join", nil)
	_, stopped := call("DELETE", "/api/remote/join", nil)
	_, hasSVG := stopped["svg"]
	c.Check("a QR code can be put away", stopped["state"] == "cancelled" && !hasSVG)
	for _, extra := range []*fakeagent.Agent{second, third} {
		call("DELETE", "/api/remote/device/"+extra.Me.ID, nil)
		extra.Stop()
	}
	c.Check("back to the one phone", wait(5, func() bool { return len(names()) == 1 }), names())

	// ---- persistence and unpairing
	stateFile := filepath.Join(config.StateDir(), "remote", "state.json")
	c.Check("pairing is saved", wait(5, func() bool { _, err := os.Stat(stateFile); return err == nil }))
	me := myID()
	st, _ = call("DELETE", fmt.Sprintf("/api/remote/device/%s", device()["id"]), nil)
	c.Check("unpair", st == 200 && wait(5, func() bool { return len(devices()) == 0 }))
	c.Check("the phone forgot this computer too", wait(5, func() bool { return !agent.HasManager(me) }))
	c.Check("its rows are gone", wait(5, func() bool {
		for _, r := range testkit.Rows(m.Snapshot()) {
			if r["engine"] == "remote" {
				return false
			}
		}
		return true
	}))
}
