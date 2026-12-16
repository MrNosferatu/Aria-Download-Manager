package app_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/appstart"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/rules"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
)

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func aria2Info(c *testkit.Client) map[string]any {
	st, s := c.CallTimeout("GET", "/api/state", nil, 5*time.Second)
	if st != 200 {
		return nil
	}
	return testkit.M(testkit.M(s)["aria2"])
}

func TestManaged(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	shim := testkit.Aria2cShim(t, dir)
	cfgPath := filepath.Join(dir, "managed.yaml")
	testkit.WriteConfig(t, cfgPath, map[string]any{
		"server":        map[string]any{"socket": filepath.Join(dir, "manager.sock")},
		"poll_interval": 0.5,
		"aria2": map[string]any{
			"managed": true, "binary": shim, "restart_on_exit": true, "startup_timeout": 15.0,
			"rpc":          map[string]any{"host": "127.0.0.1", "port": testkit.FreePort(), "secret": "managed-secret"},
			"session_file": filepath.Join(dir, "aria2.session"), "log_file": filepath.Join(dir, "aria2.log"),
			"options": map[string]any{"dir": filepath.Join(dir, "dl")},
		},
		"torrent":       map[string]any{"engine": "aria2"},
		"rules_enabled": false, "rules": []any{},
	})
	m := testkit.Start(t, cfgPath)
	running := func() bool { return testkit.Truthy(aria2Info(m.Client)["running"]) }
	c.Must("manager spawns aria2c and reaches its RPC", testkit.WaitFor(20*time.Second, running))

	info := aria2Info(m.Client)
	firstPID := int(i64(info["pid"]))
	c.Check("child pid is reported", firstPID > 0, info["pid"])
	c.Check("version comes from the child", strings.HasSuffix(testkit.S(info["version"]), "-fake"), info["version"])
	c.Check("mode is reported as managed", info["managed"] == true)
	st, err := os.Stat(filepath.Join(dir, "dl"))
	c.Check("download dir was created", err == nil && st.IsDir())
	c.Check("state flows through the managed child", testkit.WaitFor(10*time.Second, func() bool {
		_, s := m.Client.Get("/api/state")
		return len(testkit.L(s["downloads"])) > 0
	}))

	changed := func(old int) func() bool {
		return func() bool {
			info := aria2Info(m.Client)
			pid := int(i64(info["pid"]))
			return testkit.Truthy(info["running"]) && pid != 0 && pid != old
		}
	}
	_ = syscall.Kill(firstPID, syscall.SIGKILL)
	c.Check("supervisor restarts aria2c after a crash", testkit.WaitFor(25*time.Second, changed(firstPID)))
	info = aria2Info(m.Client)
	c.Check("restart counter incremented", i64(info["restarts"]) >= 1, info["restarts"])
	c.Check("crash was logged", m.Logged("exited with code"))

	before := int(i64(info["pid"]))
	st2, _ := m.Client.Post("/api/aria2/restart", nil)
	c.Check("POST /api/aria2/restart succeeds", st2 == 200)
	c.Check("explicit restart replaces the process", testkit.WaitFor(10*time.Second, changed(before)))
	final := int(i64(aria2Info(m.Client)["pid"]))

	m.Stop()
	c.Check("child is stopped when the manager exits",
		testkit.WaitFor(12*time.Second, func() bool { return !pidAlive(final) }), fmt.Sprintf("pid %d still alive", final))
}

func TestSlotPreservation(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("slot-secret", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	fake.SetGlobal("max-concurrent-downloads", "1")
	first := fake.AddLocked("FIRST.bin", 4<<30, -1, "active")
	second := fake.AddLocked("SECOND.bin", 4<<30, -1, "waiting")

	cfgPath := filepath.Join(dir, "slot.yaml")
	cfg := base(dir, fake, "slot-secret")
	cfg["history"] = map[string]any{"enabled": false}
	cfg["rules_enabled"], cfg["rules"] = false, []any{}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	ctx := context.Background()

	c.Check("only one download runs to begin with",
		fake.Status(first.GID) == "active" && fake.Status(second.GID) == "waiting")
	row := &state.Row{GID: first.GID, DownloadSpeed: 1000, Name: "FIRST.bin"}
	detail, _ := m.App.Rules.Dispatch(ctx, rules.Parse(map[string]any{"resume_after_seconds": 0.5, "preserve_slot": true}),
		"pause_resume", row)
	time.Sleep(1500 * time.Millisecond)
	c.Check("the stalled download is running again, not queued", fake.Status(first.GID) == "active",
		"FIRST=", fake.Status(first.GID), " detail=", detail)
	c.Check("the queued download did not steal the slot", fake.Status(second.GID) == "waiting",
		"SECOND=", fake.Status(second.GID))
	active := 0
	fake.With(func() {
		for _, d := range fake.Downloads {
			if d.Status == "active" {
				active++
			}
		}
	})
	c.Check("only one download is active afterwards", active == 1)
	c.Check("the action reports what it did with the slot", strings.Contains(detail, "slot"), detail)

	_, _ = m.App.Rules.Dispatch(ctx, rules.Parse(map[string]any{"resume_after_seconds": 0.5, "preserve_slot": false}),
		"pause_resume", row)
	time.Sleep(1500 * time.Millisecond)
	c.Check("preserve_slot: false leaves aria2's own behaviour alone",
		fake.Status(second.GID) == "active" && fake.Status(first.GID) == "waiting",
		"FIRST=", fake.Status(first.GID), " SECOND=", fake.Status(second.GID))
}

func TestSessionPause(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("session-secret", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	fake.SetGlobal("max-concurrent-downloads", "2")
	running := fake.AddLocked("RUNNING.bin", 4<<30, -1, "active")
	torrent := fake.AddLocked("TORRENT", 4<<30, -1, "active")
	fake.With(func() { torrent.Torrent = true })
	queued := fake.AddLocked("QUEUED.bin", 4<<30, -1, "waiting")
	mine := fake.AddLocked("MINE.bin", 4<<30, -1, "paused")
	status := func(d *fakearia2.Download) string { return fake.Status(d.GID) }

	cfgPath := filepath.Join(dir, "session.yaml")
	cfg := base(dir, fake, "session-secret")
	cfg["poll_interval"] = 0.3
	cfg["history"] = map[string]any{"enabled": false}
	cfg["rules_enabled"], cfg["rules"] = false, []any{}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	rows := func() (map[string]any, map[string]map[string]any) {
		_, s := m.Client.Get("/api/state")
		out := map[string]map[string]any{}
		for _, r := range testkit.L(s["downloads"]) {
			out[testkit.S(testkit.M(r)["gid"])] = testkit.M(r)
		}
		return s, out
	}
	pause := 800 * time.Millisecond

	code, body := m.Client.Post("/api/session/pause", nil)
	c.Check("pausing the session halts running and queued downloads",
		code == 200 && i64(body["held"]) == 3 && status(running) == "paused" && status(queued) == "paused" &&
			status(torrent) == "paused", testkit.Dump(body))

	time.Sleep(pause)
	state, shown := rows()
	c.Check("held downloads keep the status they had, at no speed",
		shown[running.GID]["status"] == "active" && testkit.Truthy(shown[running.GID]["sessionHeld"]) &&
			i64(shown[running.GID]["speed"]) == 0 && shown[queued.GID]["status"] == "waiting" &&
			shown[mine.GID]["status"] == "paused" && !testkit.Truthy(shown[mine.GID]["sessionHeld"]),
		testkit.Dump(shown))
	c.Check("the snapshot says the session is paused", testkit.M(state["session"])["paused"] == true,
		testkit.Dump(state["session"]))

	_, body = m.Client.Post("/api/downloads", map[string]any{"uris": []any{"https://example.test/later.bin"}})
	later := testkit.S(testkit.L(body["gids"])[0])
	time.Sleep(pause)
	_, shown = rows()
	c.Check("a download added meanwhile waits for the session",
		fake.Status(later) == "paused" && shown[later]["status"] == "waiting",
		fake.Status(later), " / ", shown[later]["status"])

	m.Client.Post("/api/download/"+queued.GID+"/pause", nil)
	m.Client.Post("/api/download/"+mine.GID+"/resume", nil)
	time.Sleep(pause)
	_, shown = rows()
	c.Check("pausing a held download lets go of it; resuming one holds it",
		shown[queued.GID]["status"] == "paused" && shown[mine.GID]["status"] == "waiting" && status(mine) == "paused",
		"queued=", shown[queued.GID]["status"], " mine=", shown[mine.GID]["status"])

	fake.With(func() { running.Status = "active" }) // started behind our back
	time.Sleep(pause)
	c.Check("the poller halts anything that slips past the gate", status(running) == "paused")

	raw, _ := os.ReadFile(filepath.Join(config.StateDir(), "session.json"))
	var saved map[string]any
	_ = json.Unmarshal(raw, &saved)
	_, heldHas := testkit.M(saved["held"])[running.GID]
	c.Check("the paused session is saved", saved["paused"] == true && heldHas, string(raw))

	code, _ = m.Client.Post("/api/session/resume", nil)
	time.Sleep(pause)
	c.Check("resuming the session carries on where it was",
		code == 200 && status(running) != "paused" && status(torrent) != "paused" && status(mine) != "paused" &&
			fake.Status(later) != "paused" && status(queued) == "paused")

	code, _ = m.Client.Post("/api/global/pause-all?kind=torrent", nil)
	c.Check("pause all torrents leaves direct downloads running",
		code == 200 && status(torrent) == "paused" && status(running) != "paused",
		"torrent=", status(torrent), " running=", status(running))
	code, _ = m.Client.Post("/api/global/resume-all?kind=torrent", nil)
	c.Check("resume all torrents", code == 200 && status(torrent) != "paused")
	code, _ = m.Client.Post("/api/global/pause-all?kind=direct", nil)
	c.Check("pause all direct links leaves torrents alone",
		code == 200 && status(running) == "paused" && status(torrent) != "paused")
	code, _ = m.Client.Post("/api/global/resume-all?kind=direct", nil)
	c.Check("resume all direct links, including one paused by hand",
		code == 200 && status(running) != "paused" && status(queued) != "paused")
	code, _ = m.Client.Post("/api/global/pause-all?kind=bogus", nil)
	c.Check("an unknown kind is refused", code == 400)
}

func TestHistoryClearPurges(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("hist-secret", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	done := fake.AddLocked("finished.bin", 1024, -1, "complete")
	failed := fake.AddLocked("broken.bin", 1024, -1, "error")
	fake.With(func() { done.Completed = 1024; failed.ErrorMessage = "boom" })

	cfgPath := filepath.Join(dir, "hist.yaml")
	cfg := base(dir, fake, "hist-secret")
	cfg["poll_interval"] = 0.4
	cfg["history"] = map[string]any{"enabled": true, "file": filepath.Join(dir, "history.json")}
	cfg["rules_enabled"], cfg["rules"] = false, []any{}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	historyCount := func(n int) func() bool {
		return func() bool {
			_, h := m.Client.Get("/api/history")
			return len(testkit.L(h["entries"])) == n
		}
	}
	finished := func() int {
		n := 0
		_, s := m.Client.Get("/api/state")
		for _, r := range testkit.L(s["downloads"]) {
			if st := testkit.M(r)["status"]; st == "complete" || st == "error" {
				n++
			}
		}
		return n
	}
	c.Check("both finished downloads are recorded", testkit.WaitFor(10*time.Second, historyCount(2)))
	c.Check("and both are still listed by aria2", finished() == 2)
	_, cleared := m.Client.Post("/api/history-clear", nil)
	c.Check("clear reports what it removed", i64(cleared["removed"]) == 2, testkit.Dump(cleared))
	c.Check("clear purged aria2's results too", cleared["purgedAria2Results"] == true)
	c.Check("history stays empty", testkit.WaitFor(10*time.Second, historyCount(0)))
	c.Check("the finished rows disappear from the downloads list as well",
		testkit.WaitFor(10*time.Second, func() bool { return finished() == 0 }))
}

func TestTorrentControls(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("bt-secret", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	cfgPath := filepath.Join(dir, "bt.yaml")
	cfg := base(dir, fake, "bt-secret")
	cfg["poll_interval"] = 0.3
	testkit.M(cfg["aria2"])["options"] = map[string]any{"max-overall-upload-limit": "512K"}
	cfg["history"] = map[string]any{"enabled": true, "file": filepath.Join(dir, "history.json")}
	cfg["rules_enabled"], cfg["rules"] = false, []any{}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	const mib = 1024 * 1024
	torrent := func(files ...int64) string {
		raw, _ := json.Marshal(map[string]any{"name": "pack", "files": files})
		return base64.StdEncoding.EncodeToString(raw)
	}
	opt := func(gid, key string) string { v, _ := fake.Option(gid, key); return v }
	persisted := func() map[string]any {
		raw, _ := os.ReadFile(cfgPath)
		var out map[string]any
		_ = yaml.Unmarshal(raw, &out)
		return out
	}
	global := fake.Global

	_, added := m.Client.Post("/api/downloads/file", map[string]any{"data": torrent(mib), "kind": "torrent"})
	seeder := testkit.S(testkit.L(added["gids"])[0])
	seeding := func() bool {
		var s bool
		fake.With(func() { s = fake.Downloads[seeder].Seeding })
		return s
	}
	c.Check("without download-only a finished torrent seeds", testkit.WaitFor(5*time.Second, seeding))
	counts := func() map[string]any { return testkit.M(m.Snapshot()["counts"]) }
	c.Check("the state counts it as seeding, not downloading", testkit.WaitFor(5*time.Second, func() bool {
		return i64(counts()["seeding"]) == 1 && i64(counts()["active"]) == 1
	}), counts())

	st, _ := m.Client.Post("/api/global/options", map[string]any{"options": map[string]any{"download-only": "true"}})
	c.Check("download-only is accepted as a global option", st == 200)
	c.Check("it caps aria2's overall upload at the floor", global("max-overall-upload-limit") == "1")
	p := persisted()
	_, inAria2 := testkit.M(testkit.M(p["aria2"])["options"])["download-only"]
	c.Check("it is saved as a manager setting, not an aria2 option",
		testkit.M(p["torrent"])["download_only"] == true && !inAria2, testkit.Dump(p))
	_, opts := m.Client.Get("/api/global/options")
	c.Check("the settings form reads it back, with the configured upload limit",
		opts["download-only"] == "true" && opts["max-overall-upload-limit"] == "512K", testkit.Dump(opts))
	c.Check("a torrent that was already seeding is stopped",
		testkit.WaitFor(5*time.Second, func() bool { return fake.Status(seeder) == "complete" }), fake.Status(seeder))

	_, added = m.Client.Post("/api/downloads", map[string]any{"uris": []any{"magnet:?xt=urn:btih:abc"}})
	g := testkit.S(testkit.L(added["gids"])[0])
	c.Check("new downloads get seed-time=0 and the upload floor",
		opt(g, "seed-time") == "0" && opt(g, "max-upload-limit") == "1", testkit.Dump(fake.OptionsOf(g)))

	_, added = m.Client.Post("/api/downloads/file", map[string]any{
		"data": torrent(mib, mib, mib), "kind": "torrent", "paused": true,
		"options": map[string]any{"max-download-limit": fmt.Sprint(2 * mib)}})
	gid := testkit.S(testkit.L(added["gids"])[0])
	_, detail := m.Client.Get("/api/download/" + gid)
	var prios []int64
	for _, f := range testkit.L(detail["files"]) {
		prios = append(prios, i64(testkit.M(f)["priority"]))
	}
	c.Check("detail reports a priority per file", slices.Equal(prios, []int64{1, 1, 1}), testkit.Dump(detail["files"]))
	st, _ = m.Client.Post("/api/download/"+gid+"/files", map[string]any{"levels": map[string]any{"1": 1, "2": 3, "3": 0}})
	c.Check("file priorities are accepted", st == 200)
	c.Check("only the Maximum file is selected first", opt(gid, "select-file") == "2", opt(gid, "select-file"))
	c.Check("and the torrent is held open for the next tier",
		opt(gid, "seed-ratio") == "0.0" && opt(gid, "seed-time") != "0", testkit.Dump(fake.OptionsOf(gid)))
	st, _ = m.Client.Post("/api/download/"+gid+"/files", map[string]any{"levels": map[string]any{"1": 0, "2": 0, "3": 0}})
	c.Check("choosing no file at all is refused", st == 400)

	m.Client.Post("/api/download/"+gid+"/resume", nil)
	c.Check("the Normal file follows once Maximum is done",
		testkit.WaitFor(10*time.Second, func() bool { return opt(gid, "select-file") == "1,2" }), opt(gid, "select-file"))
	c.Check("download-only applies to the last tier and the torrent ends",
		testkit.WaitFor(10*time.Second, func() bool { return fake.Status(gid) == "complete" }),
		fake.Status(gid), " ", testkit.Dump(fake.OptionsOf(gid)))
	var doneFiles []int64
	fake.With(func() { doneFiles = slices.Clone(fake.Downloads[gid].FileDone) })
	c.Check("the skipped file was never fetched", len(doneFiles) == 3 && doneFiles[2] == 0, doneFiles)
	c.Check("both wanted files are complete", len(doneFiles) == 3 && doneFiles[0] == mib && doneFiles[1] == mib, doneFiles)

	m.Client.Post("/api/global/options", map[string]any{"options": map[string]any{"download-only": "false"}})
	c.Check("switching off restores the configured upload limit", global("max-overall-upload-limit") == "512K",
		global("max-overall-upload-limit"))

	setOpt := func(k, v string) int {
		st, _ := m.Client.Post("/api/global/options", map[string]any{"options": map[string]any{k: v}})
		return st
	}
	setOpt("max-overall-download-limit", "4M")
	c.Check("slow mode is accepted as a global option", setOpt("slow-mode", "true") == 200)
	c.Check("it caps aria2's overall download at the slow limit (1M by default)",
		global("max-overall-download-limit") == "1M", global("max-overall-download-limit"))
	_, opts = m.Client.Get("/api/global/options")
	c.Check("the settings form reads it back, with the normal download limit",
		opts["slow-mode"] == "true" && opts["slow-mode-limit"] == "1M" && opts["max-overall-download-limit"] == "4M",
		testkit.Dump(opts))
	_, state := m.Client.Get("/api/state")
	slow := testkit.M(state["slowMode"])
	c.Check("the state says slow mode is on", slow["enabled"] == true && slow["limit"] == "1M" && len(slow) == 2,
		testkit.Dump(slow))
	setOpt("max-overall-download-limit", "8M")
	c.Check("editing the normal limit while slow keeps the slow one live",
		global("max-overall-download-limit") == "1M", global("max-overall-download-limit"))
	setOpt("slow-mode-limit", "300k")
	c.Check("a new slow limit applies at once while on", global("max-overall-download-limit") == "300K",
		global("max-overall-download-limit"))
	c.Check("a slow limit of 0 (no limit) is refused", setOpt("slow-mode-limit", "0") == 400)
	p = persisted()
	sm := testkit.M(p["slow_mode"])
	aopts := testkit.M(testkit.M(p["aria2"])["options"])
	_, slowInAria2 := aopts["slow-mode"]
	c.Check("slow mode is saved as a manager setting",
		sm["enabled"] == true && sm["download_limit"] == "300K" && len(sm) == 2 &&
			aopts["max-overall-download-limit"] == "8M" && !slowInAria2, testkit.Dump(p))
	setOpt("slow-mode", "false")
	c.Check("switching off restores the normal download limit", global("max-overall-download-limit") == "8M",
		global("max-overall-download-limit"))

	appstart.Uninstall()
	_, opts = m.Client.Get("/api/global/options")
	c.Check("app-autostart reads false with no login entry", opts["app-autostart"] == "false", opts["app-autostart"])
	st = setOpt("app-autostart", "true")
	_, opts = m.Client.Get("/api/global/options")
	c.Check("switching app-autostart on writes the login entry",
		st == 200 && appstart.Enabled() && opts["app-autostart"] == "true")
	st = setOpt("app-autostart", "false")
	_, statErr := os.Stat(appstart.AutostartFile())
	c.Check("switching it off hides the entry, which stays", st == 200 && !appstart.Enabled() && statErr == nil)
	_, inOpts := testkit.M(testkit.M(persisted()["aria2"])["options"])["app-autostart"]
	c.Check("it is not saved as an aria2 option", !inOpts)
	appstart.Uninstall()
}

func shimPids(port int) []int {
	var found []int
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		var pid int
		if _, err := fmt.Sscan(e.Name(), &pid); err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		cmd := string(raw)
		if strings.Contains(cmd, fakearia2.ShimName) && strings.Contains(cmd, fmt.Sprintf("--rpc-listen-port=%d", port)) {
			found = append(found, pid)
		}
	}
	return found
}

func TestOrphanHandling(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	shim := testkit.Aria2cShim(t, dir)
	port := testkit.FreePort()
	session := filepath.Join(dir, "aria2.session")
	_ = os.WriteFile(session, []byte("# session\n"), 0o644)
	cfgPath := filepath.Join(dir, "orphan.yaml")
	sock := filepath.Join(dir, "manager.sock")
	testkit.WriteConfig(t, cfgPath, map[string]any{
		"server":        map[string]any{"socket": sock},
		"poll_interval": 0.5,
		"aria2": map[string]any{
			"managed": true, "binary": shim,
			"rpc":          map[string]any{"host": "127.0.0.1", "port": port, "secret": "orphan-secret"},
			"session_file": session, "log_file": filepath.Join(dir, "aria2.log"),
			"options": map[string]any{"dir": filepath.Join(dir, "dl")},
		},
		"torrent":       map[string]any{"engine": "aria2"},
		"rules_enabled": false, "rules": []any{},
		"history": map[string]any{"enabled": false},
	})
	client := &testkit.Client{Path: sock}
	info := func() map[string]any { return aria2Info(client) }
	isRunning := func() bool { return testkit.Truthy(info()["running"]) }
	start := func() *os.Process {
		cmd := testkit.ManagerCmd("--config", cfgPath)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd.Process
	}
	exitCode := func(p *os.Process, timeout time.Duration) (int, bool) {
		done := make(chan *os.ProcessState, 1)
		go func() { st, _ := p.Wait(); done <- st }()
		select {
		case st := <-done:
			if st == nil {
				return -1, true
			}
			return st.ExitCode(), true
		case <-time.After(timeout):
			return 0, false
		}
	}
	var proc *os.Process
	defer func() {
		if proc != nil {
			_ = proc.Signal(syscall.SIGTERM)
			exitCode(proc, 15*time.Second)
		}
		for _, pid := range shimPids(port) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()

	proc = start()
	c.Check("manager starts its own aria2c", testkit.WaitFor(25*time.Second, isRunning))
	_ = proc.Signal(syscall.SIGHUP)
	code, exited := exitCode(proc, 30*time.Second)
	proc = nil
	c.Check("SIGHUP (closing the terminal) exits gracefully, not by signal", exited && code == 0, "exit code ", code)
	testkit.WaitFor(10*time.Second, func() bool { return len(shimPids(port)) == 0 })
	c.Check("no aria2c is orphaned by SIGHUP", len(shimPids(port)) == 0, shimPids(port))

	proc = start()
	c.Check("the next run starts normally", testkit.WaitFor(25*time.Second, isRunning))

	_ = proc.Signal(syscall.SIGKILL)
	exitCode(proc, 15*time.Second)
	proc = nil
	time.Sleep(time.Second)
	orphans := shimPids(port)
	c.Check("SIGKILL leaves aria2c running (nothing can catch that signal)", len(orphans) > 0, orphans)

	proc = start()
	c.Check("the next run ADOPTS the orphan instead of failing to bind the port",
		testkit.WaitFor(30*time.Second, func() bool { i := info(); return testkit.Truthy(i["running"]) && testkit.Truthy(i["adopted"]) }))
	i := info()
	c.Check("adopted instance is reported as running with its real pid",
		testkit.Truthy(i["running"]) && slices.Contains(orphans, int(i64(i["pid"]))), testkit.Dump(i))
	_ = proc.Signal(syscall.SIGTERM)
	exitCode(proc, 25*time.Second)
	proc = nil
	testkit.WaitFor(12*time.Second, func() bool { return len(shimPids(port)) == 0 })
	c.Check("stopping the manager also stops the adopted aria2c", len(shimPids(port)) == 0, shimPids(port))

	blocker, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	proc = start()
	testkit.WaitFor(20*time.Second, func() bool {
		i := info()
		_, has := i["running"]
		return has && !testkit.Truthy(i["running"]) && testkit.S(i["last_error"]) != ""
	})
	i = info()
	msg := testkit.S(i["last_error"])
	c.Check("an unrelated listener on the RPC port is reported clearly",
		i != nil && !testkit.Truthy(i["running"]) && strings.Contains(strings.ToLower(msg), "port"),
		"running=", i["running"], " err=", msg)
	conn, err := net.DialTimeout("tcp", blocker.Addr().String(), 2*time.Second)
	if err == nil {
		conn.Close()
	}
	c.Check("the foreign listener is left alone", err == nil, err)
}
