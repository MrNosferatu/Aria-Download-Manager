package rules

import (
	"context"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

func TestStalledToBack(t *testing.T) {
	e := engineWith(t, "rules_enabled: false\ntorrent:\n  stalled_to_back: {minutes: 2, below: 2K}\n")
	e.store = state.NewStore(50)
	moved := make(chan string, 4)
	e.QBMove = func(_ context.Context, gid string) error { moved <- gid; return nil }
	tor := func(gid, status string, speed int64, extra map[string]any) *state.Row {
		m := map[string]any{"gid": gid, "status": status, "downloadSpeed": speed, "isTorrent": true, "progress": 40.0, "engine": "qbittorrent"}
		for k, v := range extra {
			m[k] = v
		}
		return row(m)
	}
	eval := func(dt float64, rows ...*state.Row) {
		e.Evaluate(context.Background(), &state.Snapshot{TS: state.Now(), Downloads: rows}, dt)
	}
	got := func() string {
		select {
		case g := <-moved:
			return g
		case <-time.After(300 * time.Millisecond):
			return ""
		}
	}
	slow := tor("qb-a", "active", 1000, nil)
	httpWaiting := row(map[string]any{"gid": "qb-h", "status": "waiting", "isTorrent": false})
	seedingQueued := tor("qb-s", "waiting", 0, map[string]any{"progress": 100.0})

	eval(60, slow, httpWaiting, seedingQueued)
	eval(61, slow, httpWaiting, seedingQueued)
	check(t, "runs with automatic actions off, but only with a torrent waiting to download", got() == "")

	eval(1, slow, tor("qb-b", "waiting", 0, nil))
	check(t, "a torrent waiting: the stalled one goes back at once", got() == "qb-a")

	fast := tor("qb-a", "active", 50_000, nil)
	for i := 0; i < 3; i++ {
		eval(60, fast, tor("qb-b", "waiting", 0, nil))
	}
	check(t, "a torrent faster than the limit stays", got() == "")

	seeder := tor("qb-c", "active", 0, map[string]any{"seeder": true, "progress": 100.0})
	for i := 0; i < 3; i++ {
		eval(60, seeder, tor("qb-b", "waiting", 0, nil))
	}
	check(t, "a seeding torrent stays", got() == "")

	check(t, "off at 0 minutes", stalledRule(engineWith(t, "torrent: {stalled_to_back: {minutes: 0}}\n").cfg.View()) == nil)
	r := stalledRule(engineWith(t, "torrent: {stalled_to_back: {minutes: 10}}\n").cfg.View())
	check(t, "below defaults to 1 KiB/s", r != nil && *r.When.SpeedBelow == 1024 && r.When.ForSeconds == 600, r)
}

func TestOtherActionsSkipQBittorrent(t *testing.T) {
	e := engineWith(t, "rules:\n  - {name: kick, action: pause_resume, when: {speed_below: 1000, for_seconds: 1}}\n")
	e.store = state.NewStore(50)
	qb := row(map[string]any{"gid": "qb-x", "engine": "qbittorrent", "isTorrent": true})
	e.Evaluate(context.Background(), &state.Snapshot{TS: state.Now(), Downloads: []*state.Row{qb}}, 5)
	_, judged := e.tracked["qb-x"].rules["kick"]
	check(t, "a qBittorrent torrent is not judged by an aria2-only action", !judged)
}

func TestQueuedTorrentLinks(t *testing.T) {
	cases := []struct {
		name string
		row  map[string]any
		want bool
	}{
		{"a .torrent link", map[string]any{"firstUri": "https://x.org/a.torrent?x=1"}, true},
		{"a magnet", map[string]any{"firstUri": "magnet:?xt=urn:btih:00"}, true},
		{"named .torrent", map[string]any{"name": "B.torrent"}, true},
		{"a torrent", map[string]any{"isTorrent": true}, true},
		{"a plain link", map[string]any{"firstUri": "https://x.org/a.zip", "name": "a.zip"}, false},
	}
	for _, c := range cases {
		check(t, c.name, queuedTorrent(row(c.row)) == c.want, c.row)
	}
}
