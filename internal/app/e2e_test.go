package app_test

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
)

func TestMain(m *testing.M) {
	fakearia2.MaybeRunAria2c()
	testkit.MaybeRunManager()
	os.Exit(m.Run())
}

// base is the config every suite starts from: the fake aria2, unmanaged, and
// torrents on aria2 (a qbittorrent-nox that happens to be installed stays out).
func base(dir string, fake *fakearia2.Fake, secret string) map[string]any {
	return map[string]any{
		"server":        map[string]any{"socket": filepath.Join(dir, "manager.sock")},
		"poll_interval": 0.5,
		"aria2": map[string]any{"managed": false,
			"rpc": map[string]any{"host": "127.0.0.1", "port": fake.Port, "secret": secret}},
		"torrent": map[string]any{"engine": "aria2"},
	}
}

func i64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	case int:
		return int64(x)
	}
	return 0
}

func contains(list any, s string) bool {
	for _, v := range testkit.L(list) {
		if testkit.S(v) == s {
			return true
		}
	}
	return false
}

func TestE2E(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("test-secret", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	// Two slots until the queue has been looked at: queued.zip stays queued.
	fake.SetGlobal("max-concurrent-downloads", "2")

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := base(dir, fake, "test-secret")
	cfg["history"] = map[string]any{"enabled": true, "file": filepath.Join(dir, "history.json")}
	cfg["rules_enabled"] = true
	cfg["rules"] = []any{map[string]any{
		"name": "stall-recovery", "enabled": true,
		"when": map[string]any{"statuses": []any{"active"}, "speed_below": 51200, "for_seconds": 2,
			"min_age_seconds": 0},
		"action": "pause_resume", "resume_after_seconds": 0.5, "cooldown_seconds": 30, "max_triggers": 5,
	}}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	pinRows(t, c, "aria2", m)
	api := m.Client

	c.Section("startup")
	st, ping := api.Get("/api/intake/ping")
	c.Check("GET /api/intake/ping", st == 200 && ping["ok"] == true)
	c.Check("state stream picks up the fake downloads", testkit.WaitFor(10*time.Second, func() bool {
		_, s := api.Get("/api/state")
		return len(testkit.L(s["downloads"])) > 0
	}))
	_, state := api.Get("/api/state")
	names := map[string]bool{}
	for _, d := range testkit.L(state["downloads"]) {
		names[testkit.S(testkit.M(d)["name"])] = true
	}
	c.Check("aria2 version detected", strings.HasSuffix(testkit.S(testkit.M(state["aria2"])["version"]), "-fake"), state["aria2"])
	c.Check("seeded downloads visible", names["big.iso"] && names["movie.mkv"] && names["queued.zip"], names)
	c.Check("normalisation computes progress/eta", testkit.WaitFor(8*time.Second, func() bool {
		_, s := api.Get("/api/state")
		for _, d := range testkit.L(s["downloads"]) {
			dm := testkit.M(d)
			if dm["name"] == "movie.mkv" {
				p, _ := dm["progress"].(float64)
				return (p > 0 || i64(dm["progress"]) > 0) && dm["eta"] != nil && i64(dm["total"]) > 0
			}
		}
		return false
	}))
	queuedSeen := false
	var queued string
	for _, d := range testkit.L(state["downloads"]) {
		dm := testkit.M(d)
		if dm["status"] == "waiting" {
			queued = testkit.S(dm["gid"])
			if v, ok := dm["queuePosition"]; ok && i64(v) == 0 {
				queuedSeen = true
			}
		}
	}
	c.Check("queue position exposed", queuedSeen, testkit.Dump(state["downloads"]))
	fake.SetGlobal("max-concurrent-downloads", "5")
	st, before := api.Get("/api/config")
	c.Check("config is readable", st == 200 && before["aria2"] != nil)

	c.Section("adding downloads")
	st, added := api.Post("/api/downloads", map[string]any{
		"uris":    []any{"https://example.invalid/one.zip", "https://example.invalid/two.zip"},
		"options": map[string]any{"dir": dir, "split": 4, "header": []any{"X-Test: 1"}}})
	gids := testkit.L(added["gids"])
	c.Must("POST /api/downloads adds each URL separately", st == 200 && len(gids) == 2, testkit.Dump(added))
	split, _ := fake.Option(testkit.S(gids[0]), "split")
	c.Check("options reached aria2", split == "4", fake.OptionsOf(testkit.S(gids[0])))
	st, mirrored := api.Post("/api/downloads", map[string]any{
		"uris": []any{"https://a.invalid/f.iso", "https://b.invalid/f.iso"}, "mirrors": true})
	c.Check("mirrors mode makes one download", st == 200 && len(testkit.L(mirrored["gids"])) == 1)
	st, pausedAdd := api.Post("/api/downloads", map[string]any{"url": "https://example.invalid/later.bin", "paused": true})
	c.Check("paused add lands paused", st == 200 && fake.Status(testkit.S(testkit.L(pausedAdd["gids"])[0])) == "paused")
	st, _ = api.Post("/api/downloads", map[string]any{"uris": []any{}})
	c.Check("empty add is rejected with 400", st == 400)
	count := func() int { n := 0; fake.With(func() { n = len(fake.Downloads) }); return n }
	beforeAdd := count()
	st, bad := api.Post("/api/downloads", map[string]any{"uris": []any{"https://example.invalid/fine.zip", "not a link at all"}})
	c.Check("a list with a line that is not a link is refused whole",
		st == 400 && count() == beforeAdd && strings.Contains(testkit.Dump(bad), "not a link at all"), testkit.Dump(bad))
	st, _ = api.Post("/api/intake/add", map[string]any{"url": "file:///etc/passwd"})
	c.Check("the browser intake refuses what aria2 cannot fetch", st == 400 && count() == beforeAdd)

	_ = os.WriteFile(filepath.Join(dir, "taken.bin"), []byte("someone else's file"), 0o644)
	st, kept := api.Post("/api/downloads", map[string]any{"url": "https://example.invalid/x",
		"options": map[string]any{"dir": dir, "out": "taken.bin", "continue": "true"}})
	keptGID := testkit.S(testkit.L(kept["gids"])[0])
	cont, _ := fake.Option(keptGID, "continue")
	c.Check("continue is turned off for a file aria2 did not start", st == 200 && cont == "false", fake.OptionsOf(keptGID))
	_ = os.WriteFile(filepath.Join(dir, "ours.bin"), []byte("partial"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "ours.bin.aria2"), []byte("control"), 0o644)
	st, ours := api.Post("/api/downloads", map[string]any{"url": "https://example.invalid/y",
		"options": map[string]any{"dir": dir, "out": "ours.bin", "continue": "true"}})
	cont, _ = fake.Option(testkit.S(testkit.L(ours["gids"])[0]), "continue")
	c.Check("its own partial file (with .aria2) still resumes", st == 200 && cont == "true")

	torrent := base64.StdEncoding.EncodeToString([]byte("d8:announce3:foo4:infod4:name4:teste"))
	st, tor := api.Post("/api/downloads/file", map[string]any{"data": torrent, "kind": "torrent"})
	c.Check("POST /api/downloads/file accepts a base64 torrent", st == 200 && len(testkit.L(tor["gids"])) > 0, testkit.Dump(tor))
	st, _ = api.Post("/api/downloads/file", map[string]any{"data": "!!!not base64!!!"})
	c.Check("invalid base64 is rejected with 400", st == 400)

	c.Section("per-download commands")
	var target string
	for _, d := range testkit.L(state["downloads"]) {
		if testkit.M(d)["name"] == "movie.mkv" {
			target = testkit.S(testkit.M(d)["gid"])
		}
	}
	st, _ = api.Post("/api/download/"+target+"/pause", nil)
	c.Check("pause works", st == 200 && fake.Status(target) == "paused")
	st, _ = api.Post("/api/download/"+target+"/resume", nil)
	c.Check("resume works", st == 200 && testkit.WaitFor(5*time.Second, func() bool { return fake.Status(target) == "active" }), fake.Status(target))
	st, detail := api.Get("/api/download/" + target)
	servers := testkit.L(detail["servers"])
	c.Check("detail returns status/files/servers", st == 200 && testkit.M(detail["status"])["gid"] == target &&
		len(testkit.L(detail["files"])) == 1 && len(servers) == 1, testkit.Dump(detail))
	c.Check("detail returns a piece map", len(testkit.L(detail["pieceMap"])) > 0)
	c.Check("detail lists live connections", len(servers) > 0 && len(testkit.L(testkit.M(servers[0])["servers"])) == 2)
	st, _ = api.Post("/api/download/"+target+"/options", map[string]any{"options": map[string]any{"max-download-limit": "1M"}})
	lim, _ := fake.Option(target, "max-download-limit")
	c.Check("per-download options apply", st == 200 && lim == "1M")
	st, _ = api.Post("/api/download/"+target+"/select", map[string]any{"indices": []any{1}})
	sel, _ := fake.Option(target, "select-file")
	c.Check("file selection applies", st == 200 && sel == "1")
	st, pos := api.Post("/api/download/"+queued+"/position", map[string]any{"pos": 0, "how": "POS_SET"})
	c.Check("queue reposition works", st == 200 && pos["ok"] == true, testkit.Dump(pos))
	st, _ = api.Post("/api/download/"+queued+"/position", map[string]any{"pos": 0, "how": "NOPE"})
	c.Check("bad reposition rejected with 400", st == 400)

	c.Section("global commands")
	st, _ = api.Post("/api/global/pause-all", nil)
	anyActive := func() bool {
		a := false
		fake.With(func() {
			for _, d := range fake.Downloads {
				a = a || d.Status == "active"
			}
		})
		return a
	}
	c.Check("pause all pauses everything", st == 200 && !anyActive())
	st, _ = api.Post("/api/global/resume-all", nil)
	c.Check("resume all resumes", st == 200 && testkit.WaitFor(5*time.Second, anyActive))
	st, opts := api.Get("/api/global/options")
	c.Check("GET /api/global/options", st == 200 && opts["max-concurrent-downloads"] != nil)
	st, _ = api.Post("/api/global/options", map[string]any{"options": map[string]any{"max-concurrent-downloads": "9"}})
	c.Check("global options apply to aria2", st == 200 && fake.Global("max-concurrent-downloads") == "9")
	var persisted map[string]any
	raw, _ := os.ReadFile(cfgPath)
	_ = yaml.Unmarshal(raw, &persisted)
	c.Check("global options persist to config.yaml",
		testkit.S(testkit.M(testkit.M(persisted["aria2"])["options"])["max-concurrent-downloads"]) == "9", string(raw))

	c.Section("rules API")
	st, rules := api.Get("/api/rules")
	rl := testkit.L(rules["rules"])
	c.Check("GET /api/rules lists rules and actions", st == 200 && len(rl) > 0 &&
		testkit.M(rl[0])["name"] == "stall-recovery" && contains(rules["actions"], "pause_resume"))
	st, toggled := api.Post("/api/rules/stall-recovery/toggle", map[string]any{"enabled": false})
	c.Check("rule toggle off", st == 200 && testkit.M(toggled["rule"])["enabled"] == false)
	st, toggled = api.Post("/api/rules/stall-recovery/toggle", map[string]any{"enabled": true})
	c.Check("rule toggle on", st == 200 && testkit.M(toggled["rule"])["enabled"] == true)
	st, _ = api.Post("/api/rules/nope/toggle", map[string]any{"enabled": true})
	c.Check("unknown rule toggle is 404", st == 404)
	st, rej := api.Post("/api/rules", map[string]any{"rules": []any{map[string]any{"name": "x", "action": "boom", "when": map[string]any{}}}})
	c.Check("invalid rule set is rejected with 400", st == 400, testkit.Dump(rej))

	c.Section("live stream")
	conn, err := net.Dial("unix", api.Path)
	if err == nil {
		_, _ = conn.Write([]byte(`{"id": 1, "method": "SUBSCRIBE"}` + "\n"))
		r := bufio.NewReaderSize(conn, 64<<20)
		var kinds []string
		deadline := time.Now().Add(6 * time.Second)
		_ = conn.SetReadDeadline(deadline)
		for time.Now().Before(deadline) && countOf(kinds, "state") < 2 {
			line, err := r.ReadBytes('\n')
			if err != nil {
				break
			}
			var msg map[string]any
			if json.Unmarshal(line, &msg) == nil {
				if ev, ok := msg["event"].(string); ok {
					kinds = append(kinds, ev)
				} else {
					kinds = append(kinds, fmt.Sprintf("reply:%v", msg["id"]))
				}
			}
		}
		conn.Close()
		c.Check("the stream pushes repeated state frames", countOf(kinds, "state") >= 2, kinds)
		c.Check("the stream sends the event backlog", slices.Contains(kinds, "backlog"), kinds)
	} else {
		c.Check("the stream connects", false, err)
	}

	c.Section("stall-recovery rule")
	var stallGID, healthyGID string
	fake.With(func() { stallGID, healthyGID = fake.ByName("big.iso").GID, fake.ByName("movie.mkv").GID })
	counts := func(gid string) (p, r int) {
		fake.With(func() { d := fake.Downloads[gid]; p, r = d.PauseCount, d.ResumeCount })
		return
	}
	beforePauses, _ := counts(stallGID)
	healthyBefore, _ := counts(healthyGID)
	c.Check("rule paused the stalled download", testkit.WaitFor(20*time.Second, func() bool { p, _ := counts(stallGID); return p > beforePauses }))
	c.Check("rule resumed it again", testkit.WaitFor(10*time.Second, func() bool { p, r := counts(stallGID); return r >= p }))
	c.Check("download is running after recovery", testkit.WaitFor(5*time.Second, func() bool { return fake.Status(stallGID) == "active" }), fake.Status(stallGID))
	ruleEvents := func() []map[string]any {
		_, log := api.Get("/api/log")
		var out []map[string]any
		for _, e := range testkit.L(log["events"]) {
			if testkit.M(e)["level"] == "rule" {
				out = append(out, testkit.M(e))
			}
		}
		return out
	}
	testkit.WaitFor(15*time.Second, func() bool { return len(ruleEvents()) > 0 })
	re := ruleEvents()
	c.Check("trigger is written to the event log", len(re) > 0)
	c.Check("trigger names the rule and action", len(re) > 0 && re[0]["rule"] == "stall-recovery" && re[0]["action"] == "pause_resume", re)
	_, log := api.Get("/api/log")
	c.Check("trigger list is exposed for the UI", len(testkit.L(log["triggers"])) > 0)
	hp, _ := counts(healthyGID)
	c.Check("rule left the healthy download alone", hp == healthyBefore, healthyBefore, " -> ", hp)

	c.Section("retry")
	var oneGID, twoGID string
	fake.With(func() { oneGID, twoGID = fake.ByName("one.zip").GID, fake.ByName("two.zip").GID })
	st, retried := api.Post("/api/download/"+oneGID+"/retry", nil)
	c.Check("retry re-adds the download", st == 200 && strings.Contains(testkit.S(retried["detail"]), "re-added"), testkit.Dump(retried))

	c.Section("removal and purge")
	st, _ = api.Delete("/api/download/" + twoGID + "?force=true&purge=true")
	gone := true
	fake.With(func() { _, has := fake.Downloads[twoGID]; gone = !has })
	c.Check("DELETE removes a download", st == 200 && gone)
	st, _ = api.Post("/api/global/purge?history=false", nil)
	finishedLeft := false
	fake.With(func() {
		for _, d := range fake.Downloads {
			finishedLeft = finishedLeft || d.Status == "complete" || d.Status == "error" || d.Status == "removed"
		}
	})
	c.Check("purge clears finished results", st == 200 && !finishedLeft)

	c.Section("browser intake")
	st, ping = api.Get("/api/intake/ping")
	c.Check("intake ping reports readiness", st == 200 && ping["ok"] == true && ping["aria2"] == true, testkit.Dump(ping))
	st, us := api.Post("/api/intake/add", map[string]any{
		"url": "https://example.invalid/protected/file.iso?token=abc", "filename": "../../escape.iso",
		"referer": "https://example.invalid/page", "cookie": "session=xyz; theme=dark", "userAgent": "TestUA/1.0",
		"headers": map[string]any{"Authorization": "Bearer t"}, "dir": dir})
	c.Must("intake add succeeds", st == 200 && us["ok"] == true && i64(us["count"]) == 1, testkit.Dump(us))
	c.Check("the snapshot says when the browser last sent one", testkit.WaitFor(2*time.Second, func() bool {
		_, s := api.Get("/api/state")
		f, _ := s["capturedAt"].(float64)
		return f > 0
	}))
	got := fake.OptionsOf(testkit.S(testkit.L(us["gids"])[0]))
	c.Check("referer forwarded", got["referer"] == "https://example.invalid/page")
	c.Check("user-agent forwarded", got["user-agent"] == "TestUA/1.0")
	c.Check("cookie became a Cookie header", contains(got["header"], "Cookie: session=xyz; theme=dark"), got)
	c.Check("extra headers forwarded", contains(got["header"], "Authorization: Bearer t"), got)
	c.Check("filename is basename-only (no path escape)", got["out"] == "escape.iso", got["out"])
	c.Check("dir forwarded", got["dir"] == dir)
	st, multi := api.Post("/api/intake/add", map[string]any{"urls": []any{"https://example.invalid/a.zip", "https://example.invalid/b.zip"}})
	c.Check("intake batch add", st == 200 && i64(multi["count"]) == 2)
	st, _ = api.Post("/api/intake/add", map[string]any{})
	c.Check("intake add without a url is 400", st == 400)

	c.Section("finished-download history")
	historyFile := filepath.Join(dir, "history.json")
	entries := func() []any {
		_, h := api.Get("/api/history?limit=50")
		return testkit.L(h["entries"])
	}
	c.Check("finished downloads are recorded", testkit.WaitFor(20*time.Second, func() bool { return len(entries()) > 0 }))
	st, hist := api.Get("/api/history?limit=50")
	he := testkit.L(hist["entries"])
	c.Must("GET /api/history returns entries and a summary", st == 200 && len(he) > 0 && testkit.M(hist["summary"])["count"] != nil, testkit.Dump(hist))
	entry := testkit.M(he[0])
	es := testkit.S(entry["status"])
	c.Check("entry keeps name, size and status", testkit.S(entry["name"]) != "" &&
		(es == "complete" || es == "error" || es == "removed") && i64(entry["total"]) >= 0, testkit.Dump(entry))
	c.Check("entry keeps the URL so it can be queued again", testkit.S(entry["url"]) != "", testkit.Dump(entry))
	_, ferr := os.Stat(historyFile)
	c.Check("history is written to disk", ferr == nil)
	beforeN := len(he)
	api.Post("/api/global/purge?history=false", nil)
	time.Sleep(1500 * time.Millisecond)
	afterPurge := entries()
	c.Check("history survives aria2's purgeDownloadResult", len(afterPurge) >= beforeN, beforeN, " -> ", len(afterPurge))
	readdKey := ""
	for _, e := range afterPurge {
		if testkit.S(testkit.M(e)["url"]) != "" {
			readdKey = testkit.S(testkit.M(e)["key"])
			break
		}
	}
	if readdKey != "" {
		st, readded := api.Post("/api/history/readd", map[string]any{"key": readdKey})
		again := testkit.S(readded["gid"])
		c.Check("a past download can be queued again from history", st == 200 && again != "", testkit.Dump(readded))
		recordedAgain := func() bool {
			for _, e := range entries() {
				em := testkit.M(e)
				if em["gid"] == again && em["status"] == "complete" {
					return true
				}
			}
			return false
		}
		if again != "" && testkit.WaitFor(20*time.Second, recordedAgain) {
			st, _ := api.Delete("/api/download/" + again + "?delete_files=true")
			time.Sleep(1500 * time.Millisecond)
			c.Check("removing with its file takes it off the finished list", st == 200 && !recordedAgain(), st)
		} else {
			c.Check("the re-added download finished", false, again)
		}
	}
	st, cleared := api.Post("/api/global/purge", nil)
	afterClear := entries()
	c.Check("Clear finished forgets the history rows as well", st == 200 && i64(cleared["forgotten"]) >= 1 &&
		len(afterClear) < len(afterPurge), testkit.Dump(cleared), len(afterPurge), " -> ", len(afterClear))
	st, goneH := api.Post("/api/history-clear", nil)
	_, hasRemoved := goneH["removed"]
	c.Check("history can be cleared", st == 200 && hasRemoved, testkit.Dump(goneH))

	c.Section("error handling")
	st, errBody := api.Post("/api/download/deadbeef/pause", nil)
	c.Check("aria2 application error surfaces as 502 with its real message",
		st == 502 && strings.Contains(testkit.S(errBody["error"]), "No such download"), testkit.Dump(errBody))
	c.Check("an aria2 error is NOT reported as 'not running'",
		!strings.Contains(strings.ToLower(testkit.S(errBody["error"])), "not running"))
	st, delBody := api.Delete("/api/download/deadbeefdeadbeef?force=true&purge=true")
	c.Check("deleting an already-gone download is a clean success", st == 200 && delBody["ok"] == true, st, testkit.Dump(delBody))
	st, cfgOut := api.Get("/api/config")
	c.Check("GET /api/config hides the RPC secret", st == 200 && testkit.M(testkit.M(cfgOut["aria2"])["rpc"])["secret"] == "***")
	st, state = api.Get("/api/state")
	c.Check("aria2 status reports unmanaged mode", st == 200 && testkit.M(state["aria2"])["managed"] == false)
}

func countOf(l []string, s string) int {
	n := 0
	for _, x := range l {
		if x == s {
			n++
		}
	}
	return n
}
