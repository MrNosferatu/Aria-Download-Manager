package rules

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

type fakeFinisher struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeFinisher) Extract(_ context.Context, dl map[string]any, del bool, pending []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("extract %v %v %v", dl["name"], del, pending))
	return "extracted", nil
}

func (f *fakeFinisher) Run(_ context.Context, dl map[string]any, command string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("run %v %s", dl["name"], command))
	return "done", nil
}

func (f *fakeFinisher) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func frow(gid, name, status string, kw ...any) map[string]any {
	progress := 10.0
	if status == "complete" {
		progress = 100.0
	}
	r := map[string]any{"gid": gid, "name": name, "status": status, "downloadSpeed": int64(0), "connections": int64(0),
		"progress": progress, "total": int64(1000), "isTorrent": false}
	for i := 0; i+1 < len(kw); i += 2 {
		r[kw[i].(string)] = kw[i+1]
	}
	return r
}

func TestFinishRules(t *testing.T) {
	e := engineWith(t, `rules:
  - name: unzip
    enabled: true
    when: {event: finished, kinds: [archive]}
    action: extract
    delete_archive: true
  - name: notify
    enabled: true
    when: {event: finished, name_matches: '\.iso$'}
    action: run
    command: notify-send {name}
`)
	e.store = state.NewStore(50)
	fin := &fakeFinisher{}
	e.Finisher = fin
	e.CategoryOf = func(name string) string {
		if strings.HasSuffix(name, ".zip") {
			return "archive"
		}
		return "other"
	}
	e.Sleep = time.Sleep
	ctx := context.Background()
	tick := func(ts int, rows ...map[string]any) {
		e.Evaluate(ctx, map[string]any{"ts": float64(ts), "downloads": rows}, 1)
		time.Sleep(50 * time.Millisecond)
	}
	tick(1, frow("a", "old.zip", "complete"), frow("b", "new.zip", "active"), frow("c", "disk.iso", "active"), frow("d", "next.zip", "waiting"))
	check(t, "what had finished before the manager started fires nothing", len(fin.list()) == 0, fin.list())
	check(t, "and a finish rule never acts on running downloads", len(e.PublicState()["downloads"].(map[string]any)) == 0, e.PublicState())

	tick(2, frow("a", "old.zip", "complete"), frow("b", "new.zip", "complete"), frow("c", "disk.iso", "active"), frow("d", "next.zip", "waiting"))
	check(t, "a download that finishes fires the rule for its type, once",
		slices.Equal(fin.list(), []string{"extract new.zip true [disk.iso next.zip]"}), fin.list())
	tick(3, frow("b", "new.zip", "complete"), frow("c", "disk.iso", "complete"), frow("d", "next.zip", "waiting"))
	check(t, "not again on the next tick, and the other rule takes its own match",
		slices.Equal(fin.list()[1:], []string{"run disk.iso notify-send {name}"}), fin.list())
	seeding := frow("t", "pack.zip", "active", "isTorrent", true, "seeder", true)
	check(t, "a seeding torrent counts as finished", Finished(seeding) && !Finished(frow("m", "m", "complete", "isMetadata", true)))
	tick(4, seeding)
	calls := fin.list()
	check(t, "and fires when it starts seeding", strings.HasPrefix(calls[len(calls)-1], "extract pack.zip"), calls)
	logged := false
	for _, ev := range e.store.EventList(100) {
		logged = logged || strings.Contains(fmt.Sprint(ev["message"]), "[unzip] extracted pack.zip")
	}
	check(t, "the log records what was done", logged)

	finished := map[string]any{"event": "finished"}
	problems := Validate(map[string]any{"name": "x", "when": finished, "action": "pause_resume"})
	check(t, "a finish rule cannot pause", has(problems, "finished downloads can only"), problems)
	p := Validate(map[string]any{"name": "x", "when": finished, "action": "run"})
	check(t, "run needs its command", len(p) == 1 && p[0] == "action run needs a command", p)
	check(t, "a finish rule needs no speed", len(Validate(map[string]any{"name": "x", "when": finished, "action": "extract"})) == 0)
	check(t, "and extract is only for finished downloads",
		has(Validate(map[string]any{"name": "x", "when": map[string]any{"speed_below": 1}, "action": "extract"}), "finished downloads"))
}
