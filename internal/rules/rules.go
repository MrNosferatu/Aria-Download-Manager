// Package rules runs the custom download-action rules.
//
// A rule watches every download each poll tick. When its `when` conditions
// hold continuously for `for_seconds`, its action fires once, then the rule
// goes into `cooldown_seconds` for that download. A rule can instead fire
// once, the moment a download finishes (`when: {event: finished}`), to
// extract it or run a command.
//
// name_matches is a Go (RE2) regular expression.
package rules

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// Actions a rule can take.
var Actions = []string{"pause_resume", "force_pause_resume", "restart", "set_option", "stop", MoveToBack, "log_only", "extract", "run", DeleteFromPhone}

// FinishActions: what a rule for finished downloads can do.
var FinishActions = []string{"extract", "run", "log_only"}

// DeleteFromPhone deletes a download copied here from the phone.
const DeleteFromPhone = "delete_from_phone"

// CopiedActions: what a rule for downloads copied from the phone can do.
var CopiedActions = []string{DeleteFromPhone, "log_only"}

// SpeedSources for rules_speed_source / when.speed_source.
var SpeedSources = []string{"aria2", "measured", "hybrid"}

// ActionPhrases: how each action reads in the event log.
var ActionPhrases = map[string]string{
	"pause_resume":       "paused and resumed",
	"force_pause_resume": "force-paused and resumed",
	"restart":            "restarted",
	"set_option":         "changed options on",
	"stop":               "paused",
	MoveToBack:           "moved to the back of the queue",
	"log_only":           "noted",
	"extract":            "extracted",
	"run":                "ran its command for",
	DeleteFromPhone:      "deleted from the phone:",
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// IsFinishRule: fires when a download finishes.
func IsFinishRule(rule map[string]any) bool {
	return pyx.StrOr(orNil(pyx.M(rule["when"])["event"]), "") == "finished"
}

// IsCopiedRule: fires when a download has been copied here from the phone.
func IsCopiedRule(rule map[string]any) bool {
	return pyx.StrOr(orNil(pyx.M(rule["when"])["event"]), "") == "copied"
}

func orNil(v any) any {
	if !pyx.Truthy(v) {
		return nil
	}
	return v
}

// Finished: aria2 calls it complete, or a torrent is seeding.
func Finished(dl *state.Row) bool {
	return !dl.IsMetadata && (dl.Is(state.StatusComplete) || dl.Seeder)
}

type trackState struct {
	elapsed     float64
	triggers    int
	lastTrigger float64
	acting      bool
}

type tracker struct {
	firstSeen   float64
	activeSince float64
	rules       map[string]*trackState
	order       []string
}

func (t *tracker) state(name string) *trackState {
	st, ok := t.rules[name]
	if !ok {
		st = &trackState{}
		t.rules[name] = st
		t.order = append(t.order, name)
	}
	return st
}

// Finisher extracts and runs commands for the finish rules.
type Finisher interface {
	Extract(ctx context.Context, dl *state.Row, deleteArchive bool, pending []string) (string, error)
	Run(ctx context.Context, dl *state.Row, command string) (string, error)
}

// Engine is the rule engine.
type Engine struct {
	cfg   *config.Config
	rpc   *aria2.Client
	store *state.Store

	parseMu   sync.Mutex
	parsed    []*Rule
	parsedFor *config.View
	builtin   *Rule
	builtinOf *config.View

	mu         sync.Mutex
	tracked    map[string]*tracker
	triggerLog []map[string]any
	finished   map[string]bool
	primed     bool

	// Finisher runs extract/run (set by the app).
	Finisher Finisher
	// CategoryOf is a file name's type by the sorting lists.
	CategoryOf func(name string) string
	// Sleep is time.Sleep (tests shorten it).
	Sleep func(d time.Duration)
	// QBMove puts a qBittorrent torrent at the bottom of its queue (set by
	// the app).
	QBMove func(ctx context.Context, gid string) error
	// PhoneDelete deletes a copied download from the phone (set by the app).
	PhoneDelete func(gid string) (string, error)
}

// New makes an engine.
func New(cfg *config.Config, rpc *aria2.Client, store *state.Store) *Engine {
	return &Engine{cfg: cfg, rpc: rpc, store: store, tracked: map[string]*tracker{},
		finished: map[string]bool{}, CategoryOf: func(string) string { return "other" }, Sleep: time.Sleep}
}

// Enabled is rules_enabled.
func (e *Engine) Enabled() bool { return e.cfg.View().RulesEnabled }

// ActiveRules are the enabled, named rules, parsed once per config change.
func (e *Engine) ActiveRules() []*Rule {
	view := e.cfg.View()
	e.parseMu.Lock()
	defer e.parseMu.Unlock()
	if e.parsedFor != view {
		e.parsed = []*Rule{}
		for _, r := range e.cfg.Rules() {
			if m, ok := r.(map[string]any); ok {
				if rule := Parse(m); rule.Active {
					e.parsed = append(e.parsed, rule)
				}
			}
		}
		e.parsedFor = view
	}
	return e.parsed
}

// stalled is Settings' stalled-torrent rule, or nil while it is off.
func (e *Engine) stalled() *Rule {
	view := e.cfg.View()
	e.parseMu.Lock()
	defer e.parseMu.Unlock()
	if e.builtinOf != view {
		e.builtin, e.builtinOf = stalledRule(view), view
	}
	return e.builtin
}

func pyRepr(v any) string {
	if s, ok := v.(string); ok {
		return "'" + s + "'"
	}
	return pyx.Str(v)
}

// Validate lists a rule's problems.
func Validate(rule map[string]any) []string {
	problems := []string{}
	name := ""
	if v, ok := rule["name"]; ok {
		name = pyx.Str(v)
	}
	if strings.TrimSpace(name) == "" {
		problems = append(problems, "rule needs a name")
	}
	action := any("log_only")
	if v, ok := rule["action"]; ok {
		action = v
	}
	actionS, _ := action.(string)
	if !contains(Actions, actionS) {
		problems = append(problems, fmt.Sprintf("unknown action %s (expected one of %s)", pyRepr(action), strings.Join(Actions, ", ")))
	}
	rawWhen := rule["when"]
	if !pyx.Truthy(rawWhen) {
		rawWhen = map[string]any{}
	}
	when, ok := rawWhen.(map[string]any)
	if !ok {
		return append(problems, "'when' must be a mapping")
	}
	checkRE := func() {
		if re := when["name_matches"]; pyx.Truthy(re) {
			if _, err := regexp.Compile(pyx.Str(re)); err != nil {
				problems = append(problems, "name_matches is not a valid regex: "+err.Error())
			}
		}
	}
	if IsFinishRule(rule) {
		if !contains(FinishActions, actionS) {
			problems = append(problems, "a rule for finished downloads can only "+strings.Join(FinishActions, ", "))
		}
		if actionS == "run" && strings.TrimSpace(pyx.StrOr(orNil(rule["command"]), "")) == "" {
			problems = append(problems, "action run needs a command")
		}
		checkRE()
		return problems
	}
	if IsCopiedRule(rule) {
		if !contains(CopiedActions, actionS) {
			problems = append(problems, "a rule for downloads copied from the phone can only "+strings.Join(CopiedActions, ", "))
		}
		checkRE()
		return problems
	}
	if actionS == DeleteFromPhone {
		problems = append(problems, actionS+" is for downloads copied from the phone (when: event: copied)")
	}
	if actionS == "extract" || actionS == "run" {
		problems = append(problems, actionS+" is for finished downloads (when: event: finished)")
	}
	has := false
	for _, k := range []string{"speed_below", "speed_above", "connections_below", "progress_stuck"} {
		if _, ok := when[k]; ok {
			has = true
		}
	}
	if !has {
		problems = append(problems, "'when' needs at least one of: speed_below, speed_above, connections_below")
	}
	if fs, ok := pyx.Float(orZero(when["for_seconds"])); ok && fs < 0 {
		problems = append(problems, "for_seconds must be >= 0")
	} else if !ok {
		problems = append(problems, "for_seconds must be a number")
	}
	if actionS == "set_option" {
		if _, ok := rule["options"].(map[string]any); !ok {
			problems = append(problems, "action set_option requires an 'options' mapping")
		}
	}
	checkRE()
	return problems
}

func orZero(v any) any {
	if !pyx.Truthy(v) {
		return 0
	}
	return v
}

func num(v any) float64 { return pyx.FloatOr(orZero(v), 0) }

// SpeedSource a rule judges by (nil: the global setting).
func (e *Engine) SpeedSource(when *When) string {
	src := ""
	if when != nil {
		src = when.SpeedSource
	}
	if src == "" {
		src = e.cfg.View().RulesSpeedSource
	}
	s := "hybrid"
	if src != "" {
		s = strings.ToLower(strings.TrimSpace(src))
	}
	if contains(SpeedSources, s) {
		return s
	}
	return "hybrid"
}

// SpeedOf is the speed a rule judges by, or nil when unknown.
func (e *Engine) SpeedOf(dl *state.Row, when *When) any {
	src := e.SpeedSource(when)
	measured := dl.MeasuredSpeed
	switch src {
	case "aria2":
		return dl.DownloadSpeed
	case "measured":
		if measured == nil {
			return nil
		}
		return *measured
	}
	if measured == nil {
		return dl.DownloadSpeed
	}
	return *measured
}

func (e *Engine) matches(when *When, dl *state.Row, t *tracker, now float64) bool {
	if !contains(when.Statuses, dl.Status) {
		return false
	}
	ref := t.activeSince
	if ref == 0 {
		ref = t.firstSeen
	}
	if now-ref < when.MinAge {
		return false
	}
	if when.SpeedBelow != nil || when.SpeedAbove != nil {
		sp := e.SpeedOf(dl, when)
		if sp == nil {
			return false // no reliable measurement yet: do not act on a guess
		}
		speed := float64(sp.(int64))
		if when.SpeedBelow != nil && !(speed < *when.SpeedBelow) {
			return false
		}
		if when.SpeedAbove != nil && !(speed > *when.SpeedAbove) {
			return false
		}
	}
	if when.ConnectionsBelow != nil && !(dl.Connections < *when.ConnectionsBelow) {
		return false
	}
	if when.MinProgress != nil && dl.Progress < *when.MinProgress {
		return false
	}
	if when.MaxProgress != nil && dl.Progress > *when.MaxProgress {
		return false
	}
	return e.commonMatches(when, dl)
}

// commonMatches: the conditions both kinds of rule share.
func (e *Engine) commonMatches(when *When, dl *state.Row) bool {
	if when.MinSize != nil && dl.Total < *when.MinSize {
		return false
	}
	if when.TorrentOnly && !dl.IsTorrent {
		return false
	}
	if when.HTTPOnly && dl.IsTorrent {
		return false
	}
	return when.nameOK(dl.Name)
}

func (e *Engine) finishMatches(when *When, dl *state.Row) bool {
	if when.Kinds != nil && !contains(when.Kinds, e.CategoryOf(dl.Name)) {
		return false
	}
	return e.commonMatches(when, dl)
}

// checkFinished fires the finish rules for every download that just finished.
// Called with e.mu held.
func (e *Engine) checkFinished(ctx context.Context, rows []*state.Row, rules []*Rule) {
	live := map[string]bool{}
	var done []*state.Row
	for _, dl := range rows {
		live[dl.GID] = true
		if Finished(dl) {
			done = append(done, dl)
		}
	}
	for g := range e.finished {
		if !live[g] {
			delete(e.finished, g)
		}
	}
	if !e.primed {
		for _, dl := range done {
			e.finished[dl.GID] = true
		}
		e.primed = true
		return
	}
	pending := []string{}
	for _, dl := range rows {
		if !Finished(dl) && !dl.IsMetadata {
			pending = append(pending, dl.Name)
		}
	}
	for _, dl := range done {
		gid := dl.GID
		if e.finished[gid] {
			continue
		}
		e.finished[gid] = true
		for _, rule := range rules {
			if rule.Finish && e.finishMatches(&rule.When, dl) {
				st := &trackState{triggers: 1, lastTrigger: state.Now(), acting: true}
				go e.runAction(context.WithoutCancel(ctx), rule, judged{dl.Copy(), dl.DownloadSpeed, pending}, st)
			}
		}
	}
}

// Copied fires the rules for a download just copied here from the phone.
func (e *Engine) Copied(ctx context.Context, dl *state.Row) {
	if !e.Enabled() {
		return
	}
	dl = dl.Copy()
	// A phone's row says what it is in its job, not as aria2's do.
	dl.IsTorrent = dl.IsTorrent || dl.Job != nil && dl.Job.Kind == "torrent"
	for _, rule := range e.ActiveRules() {
		if rule.Copied && e.finishMatches(&rule.When, dl) {
			e.runAction(ctx, rule, judged{dl, dl.DownloadSpeed, nil}, &trackState{triggers: 1, lastTrigger: state.Now()})
		}
	}
}

// Evaluate judges one snapshot.
func (e *Engine) Evaluate(ctx context.Context, snapshot *state.Snapshot, dt float64) {
	now := snapshot.TS
	if now == 0 {
		now = state.Now()
	}
	var rules []*Rule
	if e.Enabled() {
		rules = e.ActiveRules()
	}
	// Settings' own rule runs whether or not automatic actions are on.
	if r := e.stalled(); r != nil {
		rules = append(append([]*Rule{}, rules...), r)
	}
	rows := snapshot.Downloads
	aria := []*state.Row{}
	for _, r := range rows {
		if r.Engine == state.EngineAria2 {
			aria = append(aria, r)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.checkFinished(ctx, aria, rules)
	live := []*Rule{}
	for _, r := range rules {
		if !r.Finish && !r.Copied {
			live = append(live, r)
		}
	}
	seen := map[string]bool{}
	for _, dl := range rows {
		gid := dl.GID
		// A magnet's metadata fetch is not a download anyone means to act on.
		if dl.IsMetadata {
			continue
		}
		seen[gid] = true
		t, ok := e.tracked[gid]
		if !ok {
			t = &tracker{firstSeen: now, rules: map[string]*trackState{}}
			e.tracked[gid] = t
		}
		if dl.Is(state.StatusActive) {
			if t.activeSince == 0 {
				t.activeSince = now
			}
		} else {
			// Leaving the active state restarts the grace period.
			t.activeSince = 0
		}
		for _, rule := range live {
			// Every other action goes through aria2's RPC.
			if rule.Action != MoveToBack && dl.Engine != state.EngineAria2 {
				continue
			}
			st := t.state(rule.Name)
			if st.acting {
				continue
			}
			when := &rule.When
			if !e.matches(when, dl, t, now) {
				st.elapsed = 0
				continue
			}
			if st.lastTrigger != 0 && now-st.lastTrigger < rule.Cooldown {
				continue
			}
			if rule.MaxTriggers > 0 && st.triggers >= rule.MaxTriggers {
				continue
			}
			if dt > 0 {
				st.elapsed += dt
			}
			if st.elapsed+1e-6 < when.ForSeconds {
				continue
			}
			// Nothing waits for its slot: keep the time, so it goes back the
			// moment something does.
			if rule.Action == MoveToBack && (!dl.Downloading() || !othersWaiting(dl, rows)) {
				continue
			}
			st.elapsed = 0
			st.triggers++
			st.lastTrigger = now
			st.acting = true
			go e.runAction(context.WithoutCancel(ctx), rule, judged{dl.Copy(), e.SpeedOf(dl, when), nil}, st)
		}
	}
	for gid := range e.tracked {
		if !seen[gid] {
			delete(e.tracked, gid)
		}
	}
}

// judged is a download as a rule saw it when it fired.
type judged struct {
	*state.Row
	speed   any      // the speed judged by (nil: not measured)
	pending []string // finish rules: what is still downloading
}

func (e *Engine) runAction(ctx context.Context, rule *Rule, dl judged, st *trackState) {
	gid := dl.GID
	name, action := rule.Name, rule.Action
	defer func() {
		e.mu.Lock()
		st.acting = false
		e.mu.Unlock()
	}()
	detail, err := e.dispatch(ctx, rule, action, dl)
	if err != nil {
		e.store.AddEvent("error", fmt.Sprintf("[%s] %s failed on %s: %s", name, action, dl.Name, errText(err)),
			map[string]any{"gid": gid, "rule": name})
		return
	}
	speed := dl.speed
	entry := map[string]any{"ts": state.Now(), "rule": name, "gid": gid, "name": dl.Name,
		"action": action, "speed": speed, "detail": detail}
	e.mu.Lock()
	e.triggerLog = append([]map[string]any{entry}, e.triggerLog...)
	if len(e.triggerLog) > 200 {
		e.triggerLog = e.triggerLog[:200]
	}
	e.mu.Unlock()
	phrase, ok := ActionPhrases[action]
	if !ok {
		phrase = action
	}
	msg := fmt.Sprintf("[%s] %s %s", name, phrase, dl.Name)
	if detail != "" {
		msg += " (" + detail + ")"
	}
	e.store.AddEvent("rule", msg, map[string]any{"gid": gid, "rule": name, "action": action, "speed": speed})
}

// errText is str(exc): an aria2 error reads "method: [code] message".
func errText(err error) string { return err.Error() }

func (e *Engine) sleep(seconds float64) {
	if seconds > 0 {
		e.Sleep(time.Duration(seconds * float64(time.Second)))
	}
}

func (e *Engine) dispatch(ctx context.Context, rule *Rule, action string, dl judged) (string, error) {
	gid := dl.GID
	speed := pyx.Str(dl.speed)
	switch action {
	case "log_only":
		return speed + " B/s", nil
	case "pause_resume", "force_pause_resume":
		force := action == "force_pause_resume"
		preserve := rule.PreserveSlot
		// Pausing frees a concurrency slot and aria2 starts the next queued
		// download: remember who was running so the slot can be taken back.
		before := map[string]bool{}
		if preserve {
			before = e.activeGIDs(ctx)
		}
		if _, err := e.rpc.Pause(ctx, gid, force); err != nil {
			return "", err
		}
		e.sleep(rule.ResumeAfter)
		if _, err := e.rpc.Unpause(ctx, gid); err != nil {
			return "", err
		}
		note := "was " + speed + " B/s"
		if preserve {
			note += "; " + e.reclaimSlot(ctx, gid, before, 6)
		}
		return note, nil
	case "stop":
		if _, err := e.rpc.Pause(ctx, gid, rule.Force); err != nil {
			return "", err
		}
		return "paused, left paused", nil
	case "set_option":
		raw := rule.Options
		options := map[string]any{}
		parts := []string{}
		for _, k := range pyx.SortedKeys(raw) {
			v := pyx.Stringify(raw[k])
			options[k] = v
			parts = append(parts, k+"="+pyx.Str(v))
		}
		if _, err := e.rpc.ChangeOption(ctx, gid, options); err != nil {
			return "", err
		}
		return strings.Join(parts, ", "), nil
	case "restart":
		return e.restart(ctx, gid)
	case MoveToBack:
		return e.moveToBack(ctx, dl)
	case DeleteFromPhone:
		if e.PhoneDelete == nil {
			return "", errors.New("the phone is not available")
		}
		return e.PhoneDelete(gid)
	case "extract", "run":
		if e.Finisher == nil {
			return "", errors.New("finish actions are not available")
		}
		if action == "extract" {
			pending := dl.pending
			if pending == nil {
				pending = []string{}
			}
			return e.Finisher.Extract(ctx, dl.Row, rule.DeleteArchive, pending)
		}
		return e.Finisher.Run(ctx, dl.Row, rule.Command)
	}
	return "", fmt.Errorf("unknown action '%s'", action)
}

func (e *Engine) activeGIDs(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	v, err := e.rpc.Call(ctx, "aria2.tellActive", []any{"gid"})
	if err != nil {
		return out
	}
	for _, r := range pyx.L(v) {
		if g := pyx.S(pyx.M(r)["gid"]); g != "" {
			out[g] = true
		}
	}
	return out
}

// reclaimSlot makes sure the download just resumed is the one that runs
// again: with max-concurrent-downloads saturated, the download that grabbed
// the freed slot is bounced.
func (e *Engine) reclaimSlot(ctx context.Context, gid string, before map[string]bool, attempts int) string {
	for attempt := 0; attempt < attempts; attempt++ {
		st, err := e.rpc.TellStatus(ctx, gid, []string{"status"})
		var aerr *aria2.Error
		if errors.As(err, &aerr) {
			return "download is gone"
		}
		status := pyx.Str(st["status"])
		if err != nil {
			status = "None"
		}
		if status == "active" {
			if attempt == 0 {
				return "kept its slot"
			}
			return "slot reclaimed"
		}
		if status != "waiting" && status != "paused" {
			return "ended up " + status
		}
		withPosition := true
		if _, err := e.rpc.ChangePosition(ctx, gid, 0, "POS_SET"); err != nil {
			withPosition = false
		}
		var intruders []string
		for g := range e.activeGIDs(ctx) {
			if !before[g] && g != gid {
				intruders = append(intruders, g)
			}
		}
		if len(intruders) > 0 && withPosition {
			victim := intruders[0]
			if _, err := e.rpc.Pause(ctx, victim, false); err == nil {
				// Pausing put the victim at the head of the queue; put ours back.
				if _, err := e.rpc.ChangePosition(ctx, gid, 0, "POS_SET"); err == nil {
					e.sleep(0.6)
				}
			}
			_, _ = e.rpc.Unpause(ctx, victim)
		}
		e.sleep(0.5)
	}
	return "could not get its slot back — it is queued next"
}

var restartKeep = []string{"dir", "out", "referer", "user-agent", "header", "split",
	"max-connection-per-server", "min-split-size", "max-download-limit", "all-proxy",
	"http-user", "http-passwd", "check-integrity", "continue"}

// restart removes the download and re-adds it with the same URIs and options.
func (e *Engine) restart(ctx context.Context, gid string) (string, error) {
	rows, err := e.rpc.GetURIs(ctx, gid)
	if err != nil {
		return "", err
	}
	uris := []string{}
	for _, u := range rows {
		if s := pyx.S(pyx.M(u)["uri"]); s != "" {
			uris = append(uris, s)
		}
	}
	if len(uris) == 0 {
		return "", errors.New("no re-addable URIs (torrent/metadata download)")
	}
	options, err := e.rpc.GetOption(ctx, gid)
	if err != nil {
		return "", err
	}
	slim := map[string]any{}
	for _, k := range restartKeep {
		if v, ok := options[k]; ok && v != nil && v != "" {
			slim[k] = v
		}
	}
	_, _ = e.rpc.Remove(ctx, gid, true)
	_, _ = e.rpc.RemoveResult(ctx, gid)
	newGID, err := e.rpc.AddURI(ctx, uris, slim, -1)
	if err != nil {
		return "", err
	}
	return "re-added as " + newGID, nil
}

// TriggerLog is a copy of the newest-first log.
func (e *Engine) TriggerLog(limit int) []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	if limit > len(e.triggerLog) || limit < 0 {
		limit = len(e.triggerLog)
	}
	return append([]map[string]any{}, e.triggerLog[:limit]...)
}

// TriggersFor is what the actions did to one download, newest first,
// followed back through every restart.
func (e *Engine) TriggersFor(gid string) []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	gids := map[string]bool{gid: true}
	for {
		added := false
		for _, t := range e.triggerLog {
			if t["action"] != "restart" {
				continue
			}
			newer := strings.TrimPrefix(pyx.Str(t["detail"]), "re-added as ")
			old := pyx.StrOr(t["gid"], "")
			if gids[newer] && !gids[old] {
				gids[old] = true
				added = true
			}
		}
		if !added {
			break
		}
	}
	out := []map[string]any{}
	for _, t := range e.triggerLog {
		if gids[pyx.Str(t["gid"])] {
			out = append(out, t)
		}
	}
	return out
}

// PublicState is per-download rule progress for the UI's countdown badges.
func (e *Engine) PublicState() map[string]any {
	rules := map[string]*Rule{}
	for _, r := range e.ActiveRules() {
		rules[r.Name] = r
	}
	downloads := map[string]any{}
	e.mu.Lock()
	for gid, t := range e.tracked {
		entries := map[string]any{}
		for _, name := range t.order {
			st := t.rules[name]
			rule, ok := rules[name]
			if !ok {
				continue
			}
			threshold := rule.When.ForSeconds
			if st.elapsed <= 0 && st.triggers == 0 && !st.acting {
				continue
			}
			entries[name] = map[string]any{"elapsed": pyx.Round(st.elapsed, 1), "threshold": threshold,
				"triggers": st.triggers, "acting": st.acting}
		}
		if len(entries) > 0 {
			downloads[gid] = entries
		}
	}
	e.mu.Unlock()
	return map[string]any{"enabled": e.Enabled(), "downloads": downloads}
}

// Restart re-adds a download from its URIs (the Retry button); says what it did.
func (e *Engine) Restart(ctx context.Context, gid string) (string, error) { return e.restart(ctx, gid) }

// Dispatch runs one action on a download now, as rule would.
func (e *Engine) Dispatch(ctx context.Context, rule *Rule, action string, dl *state.Row) (string, error) {
	return e.dispatch(ctx, rule, action, judged{dl, dl.DownloadSpeed, nil})
}
