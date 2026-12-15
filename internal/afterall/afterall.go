// Package afterall shuts down or suspends once the downloads are done: a
// one-off choice that waits until nothing is downloading or queued and no
// finish action is busy, counts down in the state, then clears itself before
// running the command.
package afterall

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// Actions it can take.
var Actions = []string{"shutdown", "suspend"}

var words = map[string]string{"shutdown": "Shutting down", "suspend": "Suspending"}

func verb(action string) string {
	if action == "shutdown" {
		return "shut down"
	}
	return "suspend"
}

// Downloading: something is still to finish, running (not just sharing) or queued.
func Downloading(snapshot map[string]any) bool {
	for _, dl := range state.Rows(snapshot) {
		if dl["engine"] == "remote" {
			continue
		}
		st := dl["status"]
		if st == "waiting" || (st == "active" && !pyx.Truthy(dl["seeder"])) {
			return true
		}
	}
	return false
}

// Busy reports a finish action still running.
type Busy interface{ Busy() bool }

// AfterAll is the one-off choice.
type AfterAll struct {
	cfg      *config.Config
	store    *state.Store
	finisher Busy
	onEvent  func(level, msg string, extra map[string]any)

	mu       sync.Mutex
	action   string
	deadline float64
	timer    *time.Timer
}

// New wires it.
func New(cfg *config.Config, store *state.Store, finisher Busy, onEvent func(string, string, map[string]any)) *AfterAll {
	return &AfterAll{cfg: cfg, store: store, finisher: finisher, onEvent: onEvent}
}

func (a *AfterAll) countdown() float64 { return a.cfg.Float("finish.countdown_seconds", 60) }

// Command for an action.
func (a *AfterAll) Command(action string) []string {
	def := []string{"systemctl", "poweroff"}
	if action != "shutdown" {
		def = []string{"systemctl", "suspend"}
	}
	l := pyx.L(a.cfg.GetOr("finish."+action+"_command", nil))
	if len(l) == 0 {
		return def
	}
	out := make([]string, len(l))
	for i, v := range l {
		out[i] = pyx.Str(v)
	}
	return out
}

// Status for the snapshot.
func (a *AfterAll) Status() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	var deadline, left any
	if a.deadline != 0 {
		deadline = a.deadline
		l := a.deadline - state.Now()
		if l < 0 {
			l = 0
		}
		left = pyx.RoundInt(l)
	}
	return map[string]any{"action": a.action, "deadline": deadline, "secondsLeft": left}
}

// Set chooses an action ("" cancels).
func (a *AfterAll) Set(action string) error {
	action = strings.ToLower(action)
	if action != "" && action != "shutdown" && action != "suspend" {
		return fmt.Errorf("action must be %s, or empty to cancel", strings.Join(Actions, " or "))
	}
	a.mu.Lock()
	before := a.action
	a.stopLocked()
	a.action = action
	a.mu.Unlock()
	if action != "" {
		a.onEvent("info", "Will "+verb(action)+" when downloads finish", nil)
		a.Observe(a.store.Snapshot())
	} else if before != "" {
		a.onEvent("info", "Cancelled: nothing happens when downloads finish", nil)
	}
	return nil
}

func (a *AfterAll) busy(snapshot map[string]any) bool {
	return Downloading(snapshot) || (a.finisher != nil && a.finisher.Busy())
}

// Observe each snapshot.
func (a *AfterAll) Observe(snapshot map[string]any) {
	level, msg := a.observe(snapshot)
	if msg != "" {
		a.onEvent(level, msg, nil)
	}
}

// observe does the work under the lock; the event to log goes out after.
func (a *AfterAll) observe(snapshot map[string]any) (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.action == "" {
		return "", ""
	}
	if a.busy(snapshot) {
		if a.deadline != 0 {
			a.stopLocked()
			return "info", "A download started, so the countdown stopped. Waiting for it to finish."
		}
		return "", ""
	}
	if a.deadline == 0 {
		cd := a.countdown()
		a.deadline = state.Now() + cd
		deadline := a.deadline
		a.timer = time.AfterFunc(time.Duration(cd*float64(time.Second)), func() { a.fire(deadline) })
		return "warn", fmt.Sprintf("All downloads have finished. %s in %d s.", words[a.action], int(cd))
	}
	return "", ""
}

func (a *AfterAll) stopLocked() {
	a.deadline = 0
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
}

func (a *AfterAll) fire(deadline float64) {
	a.mu.Lock()
	if a.deadline != deadline {
		a.mu.Unlock()
		return
	}
	// The poller may be slow while idle: look again before acting.
	if a.action == "" || a.busy(a.store.Snapshot()) {
		a.deadline = 0
		a.mu.Unlock()
		return
	}
	action := a.action
	a.action, a.deadline, a.timer = "", 0, nil
	a.mu.Unlock()
	a.onEvent("warn", words[action]+" now", nil)
	argv := a.Command(action)
	cmd := exec.Command(argv[0], argv[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if ee, ok := err.(*exec.ExitError); ok {
			if msg == "" {
				msg = fmt.Sprintf("exit %d", ee.ExitCode())
			}
		} else {
			msg = err.Error()
		}
		a.onEvent("error", "Couldn’t "+verb(action)+": "+msg, nil)
	}
}
