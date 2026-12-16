package rules

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

func engineWith(t *testing.T, yaml string) *Engine {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return &Engine{cfg: cfg, tracked: map[string]*tracker{}, finished: map[string]bool{}}
}

func row(kw map[string]any) *state.Row {
	out := map[string]any{"gid": "g", "status": "active", "downloadSpeed": int64(0), "measuredSpeed": nil,
		"connections": int64(4), "progress": 10.0, "total": int64(1 << 30), "isTorrent": false, "name": "f.bin"}
	for k, v := range kw {
		out[k] = v
	}
	return state.FromMap(out)
}

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func TestRuleTiming(t *testing.T) {
	e := engineWith(t, "{}\n")
	when := map[string]any{"statuses": []any{"active"}, "speed_below": int64(256000),
		"for_seconds": int64(1), "min_age_seconds": int64(8)}
	now := 1000.0
	queuedLongAgo := &tracker{firstSeen: now - 600, activeSince: now - 1}
	check(t, "a just-started download is inside its grace period even after a long wait",
		!e.matches(w(when), row(nil), queuedLongAgo, now))
	runningAWhile := &tracker{firstSeen: now - 600, activeSince: now - 30}
	check(t, "a download that has been running past the grace period is judged",
		e.matches(w(when), row(nil), runningAWhile, now))
	check(t, "a queued download is never matched",
		!e.matches(w(when), row(map[string]any{"status": "waiting"}), runningAWhile, now))
	check(t, "a paused download is never matched",
		!e.matches(w(when), row(map[string]any{"status": "paused"}), runningAWhile, now))

	lagging := row(map[string]any{"downloadSpeed": int64(5_000_000), "measuredSpeed": int64(0)})
	check(t, "the measured delta is used by default, so a stall is seen at once",
		e.matches(w(when), lagging, runningAWhile, now))
	aria := with(when, "speed_source", "aria2")
	check(t, "speed_source: aria2 opts back into the smoothed average", !e.matches(w(aria), lagging, runningAWhile, now))
	check(t, "measured speed is what gets reported for a trigger", e.SpeedOf(lagging, w(when)) == int64(0))
	check(t, "aria2's figure is reported when asked for",
		e.SpeedOf(lagging, w(map[string]any{"speed_source": "aria2"})) == int64(5_000_000))
	check(t, "a missing measurement falls back to aria2's number",
		e.SpeedOf(row(map[string]any{"downloadSpeed": int64(1234)}), w(when)) == int64(1234))
}

func TestSpeedSources(t *testing.T) {
	e := engineWith(t, "{}\n")
	lagging := state.FromMap(map[string]any{"downloadSpeed": int64(5_000_000), "measuredSpeed": int64(0)})
	fresh := state.FromMap(map[string]any{"downloadSpeed": int64(5_000_000), "measuredSpeed": nil})
	src := func(s string) map[string]any { return map[string]any{"speed_source": s} }
	check(t, "hybrid is the default", e.SpeedSource(nil) == "hybrid")
	check(t, "an unknown value falls back to hybrid", e.SpeedSource(w(src("nonsense"))) == "hybrid")
	check(t, "aria2 source reports aria2's average", e.SpeedOf(lagging, w(src("aria2"))) == int64(5_000_000))
	check(t, "measured source reports the write speed", e.SpeedOf(lagging, w(src("measured"))) == int64(0))
	check(t, "measured source reports unknown when there is no sample yet", e.SpeedOf(fresh, w(src("measured"))) == nil)
	check(t, "hybrid prefers the measurement", e.SpeedOf(lagging, w(src("hybrid"))) == int64(0))
	check(t, "hybrid falls back to aria2 without a measurement", e.SpeedOf(fresh, w(src("hybrid"))) == int64(5_000_000))

	g := engineWith(t, "rules_speed_source: aria2\n")
	check(t, "the global setting applies when a rule says nothing", g.SpeedOf(lagging, nil) == int64(5_000_000))
	check(t, "a rule overrides the global setting", g.SpeedOf(lagging, w(src("measured"))) == int64(0))

	tr := &tracker{firstSeen: 0, activeSince: 1}
	r := row(map[string]any{"progress": 5.0, "downloadSpeed": fresh.DownloadSpeed, "measuredSpeed": nil})
	strict := map[string]any{"statuses": []any{"active"}, "speed_below": int64(1000),
		"speed_source": "measured", "min_age_seconds": int64(0)}
	check(t, "a rule does not fire while the measured speed is unknown", !e.matches(w(strict), r, tr, 100))
}

func TestRuleDownloadType(t *testing.T) {
	e := engineWith(t, "{}\n")
	tr := &tracker{firstSeen: 0}
	torrentMap := map[string]any{"status": "active", "isTorrent": true, "connections": int64(8), "progress": 10.0,
		"total": int64(100), "name": "a.torrent", "downloadSpeed": int64(0), "measuredSpeed": int64(0)}
	torrent := state.FromMap(torrentMap)
	plain := state.FromMap(with(with(torrentMap, "isTorrent", false), "name", "a.bin"))
	both := map[string]any{"statuses": []any{"active"}}
	check(t, "by default a rule judges either kind", e.matches(w(both), torrent, tr, 1e6) && e.matches(w(both), plain, tr, 1e6))
	onlyT := with(both, "torrent_only", true)
	check(t, "torrents only skips a plain download", e.matches(w(onlyT), torrent, tr, 1e6) && !e.matches(w(onlyT), plain, tr, 1e6))
	onlyP := with(both, "http_only", true)
	check(t, "normal downloads only skips a torrent", e.matches(w(onlyP), plain, tr, 1e6) && !e.matches(w(onlyP), torrent, tr, 1e6))
}

func TestTriggersFor(t *testing.T) {
	e := engineWith(t, "{}\n")
	tr := func(ts int, rule, gid, action, detail string) map[string]any {
		return map[string]any{"ts": ts, "rule": rule, "gid": gid, "action": action, "detail": detail}
	}
	e.triggerLog = []map[string]any{
		tr(5, "Stall kick", "new", "pause_resume", ""),
		tr(4, "Dead torrent", "old", "restart", "re-added as new"),
		tr(3, "Stall kick", "old", "pause_resume", ""),
		tr(2, "Stall kick", "other", "pause_resume", ""),
		tr(1, "Dead torrent", "older", "restart", "re-added as old"),
	}
	ts := func(gid string) []int {
		out := []int{}
		for _, x := range e.TriggersFor(gid) {
			out = append(out, x["ts"].(int))
		}
		return out
	}
	check(t, "its own triggers, and those before each restart that made it", slices.Equal(ts("new"), []int{5, 4, 3, 1}), ts("new"))
	check(t, "another download's are left out", slices.Equal(ts("other"), []int{2}))
	check(t, "none for a download nothing touched", len(ts("quiet")) == 0)
}

func TestMetadataNotTracked(t *testing.T) {
	e := engineWith(t, "rules_enabled: false\n")
	meta := state.Normalize(map[string]any{
		"gid": "m1", "status": "complete", "totalLength": "12361", "completedLength": "12361",
		"infoHash": "abc", "followedBy": []any{"r1"},
		"bittorrent": map[string]any{"info": map[string]any{"name": "[METADATA]Some.Release.mkv"}},
		"files":      []any{map[string]any{"path": "[METADATA]Some.Release.mkv", "uris": []any{}}},
	})
	real := state.Normalize(map[string]any{
		"gid": "r1", "status": "active", "totalLength": "10", "completedLength": "1",
		"infoHash": "abc", "following": "m1",
		"bittorrent": map[string]any{"info": map[string]any{"name": "Some.Release.mkv"}},
		"files":      []any{map[string]any{"path": "/dl/Some.Release.mkv", "uris": []any{}}},
	})
	e.Evaluate(context.Background(), &state.Snapshot{Downloads: []*state.Row{meta, real}}, 1)
	keys := []string{}
	for k := range e.tracked {
		keys = append(keys, k)
	}
	check(t, "rules skip it, so a stall rule cannot act on it", slices.Equal(keys, []string{"r1"}), keys)
}

// w is a rule's conditions as written, parsed.
func w(m map[string]any) *When {
	x := parseWhen(m)
	return &x
}

func TestParse(t *testing.T) {
	r := Parse(map[string]any{"name": "a", "when": map[string]any{"speed_below": nil, "kinds": []any{5},
		"statuses": []any{1}, "name_matches": "(", "for_seconds": "x"}})
	check(t, "defaults", r.Active && r.Action == "log_only" && r.ResumeAfter == 1.5 && r.PreserveSlot && !r.Finish)
	check(t, "a set but null threshold reads 0", r.When.SpeedBelow != nil && *r.When.SpeedBelow == 0)
	check(t, "unset thresholds stay unset", r.When.SpeedAbove == nil && r.When.MinSize == nil)
	check(t, "kinds that are all junk match nothing", r.When.Kinds != nil && len(r.When.Kinds) == 0)
	check(t, "statuses that are all junk match nothing", len(r.When.Statuses) == 0)
	check(t, "a bad pattern matches nothing", !r.When.nameOK("x"))
	check(t, "a non-number wait reads 0", r.When.ForSeconds == 0)
	check(t, "statuses default to active", slices.Equal(Parse(map[string]any{}).When.Statuses, []string{"active"}))
	check(t, "switched off", !Parse(map[string]any{"name": "a", "enabled": false}).Active)
	check(t, "unnamed", !Parse(map[string]any{"enabled": true}).Active)
	check(t, "finish rule", Parse(map[string]any{"when": map[string]any{"event": "finished"}}).Finish)

	e := engineWith(t, "rules:\n  - {name: one}\n")
	first := e.ActiveRules()
	check(t, "parsed once", len(first) == 1 && first[0].Name == "one" && &e.ActiveRules()[0] == &first[0])
	e.cfg.SetRules([]any{map[string]any{"name": "two"}, map[string]any{"name": "off", "enabled": false}})
	now := e.ActiveRules()
	check(t, "a rules change is picked up", len(now) == 1 && now[0].Name == "two", now)
}
