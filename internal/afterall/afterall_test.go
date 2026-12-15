package afterall

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

type busyFlag struct{ busy atomic.Bool }

func (b *busyFlag) Busy() bool { return b.busy.Load() }

func row(gid, name, status string, seeder bool) *state.Row {
	return &state.Row{GID: gid, Name: name, Status: status, Seeder: seeder, Engine: state.EngineAria2}
}

func snap(rows ...*state.Row) map[string]any { return map[string]any{"downloads": rows} }

func TestAfterAll(t *testing.T) {
	check := func(name string, ok bool, detail ...any) {
		t.Helper()
		if !ok {
			t.Errorf("FAIL %s %v", name, detail)
		}
	}
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmp)
	log := filepath.Join(tmp, "power.log")
	cfgPath := filepath.Join(tmp, "cfg.yaml")
	_ = os.WriteFile(cfgPath, []byte("finish:\n  countdown_seconds: 0.4\n"+
		"  shutdown_command: [sh, -c, \"echo shutdown >> "+log+"\"]\n"+
		"  suspend_command: [sh, -c, \"echo suspend >> "+log+"\"]\n"), 0o644)
	cfg, err := config.New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store := state.NewStore(10)
	var mu sync.Mutex
	var events []string
	jobs := &busyFlag{}
	after := New(cfg, store, jobs, func(_, msg string, _ map[string]any) { mu.Lock(); events = append(events, msg); mu.Unlock() })
	read := func() string { b, _ := os.ReadFile(log); return string(b) }

	busy := snap(row("a", "a.zip", "active", false), row("p", "p.iso", "paused", false))
	store.SetSnapshot(busy)
	_ = after.Set("shutdown")
	check("while something downloads it only waits", after.Status()["action"] == "shutdown" && after.Status()["deadline"] == nil)
	check("paused downloads and seeding torrents do not hold it back",
		!Downloading(snap(row("p", "p", "paused", false), row("s", "s", "active", true))))

	done := snap(row("a", "a.zip", "complete", false), row("p", "p.iso", "paused", false))
	store.SetSnapshot(done)
	after.Observe(done)
	counting := false
	mu.Lock()
	seen := append([]string{}, events...)
	mu.Unlock()
	for _, e := range seen {
		counting = counting || strings.Contains(e, "Shutting down in")
	}
	check("once everything is done it counts down, in the state", after.Status()["secondsLeft"] != nil && counting, seen)
	store.SetSnapshot(busy)
	after.Observe(busy)
	check("a download starting puts it back to waiting", after.Status()["deadline"] == nil)
	time.Sleep(600 * time.Millisecond)
	_, err = os.Stat(log)
	check("and nothing runs meanwhile", err != nil)

	empty := snap()
	store.SetSnapshot(empty)
	after.Observe(empty)
	time.Sleep(800 * time.Millisecond)
	check("when the minute is up it runs, once", read() == "shutdown\n", read())
	check("and the choice is gone: it never acts again by surprise", after.Status()["action"] == "")
	after.Observe(empty)
	time.Sleep(600 * time.Millisecond)
	check("(even with nothing downloading)", read() == "shutdown\n")

	_ = after.Set("suspend")
	check("set with nothing downloading, it counts down at once", after.Status()["deadline"] != nil)
	_ = after.Set("")
	time.Sleep(600 * time.Millisecond)
	check("Cancel stops it", read() == "shutdown\n" && after.Status()["action"] == "")

	jobs.busy.Store(true)
	_ = after.Set("suspend")
	check("an extraction still running holds it back", after.Status()["deadline"] == nil)
	jobs.busy.Store(false)
	after.Observe(empty)
	time.Sleep(800 * time.Millisecond)
	check("and it goes once that is done", read() == "shutdown\nsuspend\n", read())
	check("only shut down or suspend are offered", after.Set("reboot") != nil)
}
