// Package state polls aria2, normalises its rows and fans snapshots out to
// the socket's stream subscribers.
package state

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Samples kept per download, and the shortest span worth dividing by. At the
// default 1s poll interval this measures speed over roughly three seconds.
const (
	SpeedSamples   = 4
	MinSpeedWindow = 1.5
	// MetadataPrefix: aria2 names a magnet's metadata fetch after the torrent,
	// with this in front.
	MetadataPrefix = "[METADATA]"
)

func toInt(v any) int64 { return pyx.IntOr(v, 0) }

// Now is time.time().
func Now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func basename(p string) string {
	if p == "" {
		return ""
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// DeriveName is a download's display name.
func DeriveName(item map[string]any) string {
	info := pyx.M(pyx.M(item["bittorrent"])["info"])
	if pyx.Truthy(info["name"]) {
		return pyx.Str(info["name"])
	}
	files := pyx.L(item["files"])
	if len(files) > 0 {
		f := pyx.M(files[0])
		if path := pyx.S(f["path"]); path != "" {
			if b := basename(strings.TrimRight(path, "/")); b != "" {
				return b
			}
			return path
		}
		uris := pyx.L(f["uris"])
		if len(uris) > 0 {
			if uri := pyx.S(pyx.M(uris[0])["uri"]); uri != "" {
				if b := basename(strings.SplitN(uri, "?", 2)[0]); b != "" {
					return b
				}
				return uri
			}
		}
	}
	if ih := pyx.S(item["infoHash"]); ih != "" {
		if len(ih) > 16 {
			ih = ih[:16]
		}
		return "[metadata] " + ih
	}
	return pyx.StrOr(item["gid"], "?")
}

// IsMetadata: a magnet's metadata fetch, the throwaway download aria2 runs
// first. Its path is just the name, never absolute.
func IsMetadata(item map[string]any) bool {
	files := pyx.L(item["files"])
	path := ""
	if len(files) > 0 && pyx.Truthy(pyx.M(files[0])["path"]) {
		path = pyx.Str(pyx.M(files[0])["path"])
	}
	name := ""
	if v := pyx.M(pyx.M(item["bittorrent"])["info"])["name"]; pyx.Truthy(v) {
		name = pyx.Str(v)
	}
	if !strings.HasPrefix(name, MetadataPrefix) && !strings.HasPrefix(path, MetadataPrefix) {
		return false
	}
	return !filepath.IsAbs(path)
}

// ShownSpeed is the one speed a download shows, everywhere it is shown: the
// measured one wins when it clearly disagrees with aria2's long average.
func ShownSpeed(row *Row) int64 {
	speed := row.DownloadSpeed
	if row.Engine != EngineQBit && row.MeasuredSpeed != nil {
		m := float64(*row.MeasuredSpeed)
		if math.Abs(m-float64(speed)) > math.Max(65536, float64(speed)*0.35) {
			return int64(m)
		}
	}
	return speed
}

// optStr is an aria2 string field that may be missing.
func optStr(v any) *string {
	if v == nil {
		return nil
	}
	s := pyx.Str(v)
	return &s
}

// Normalize turns an aria2 status into a row.
func Normalize(item map[string]any) *Row {
	total := toInt(item["totalLength"])
	done := toInt(item["completedLength"])
	speed := toInt(item["downloadSpeed"])
	files := pyx.L(item["files"])
	var eta *int64
	if speed > 0 && total > done {
		eta = Ptr(int64(pyx.RoundInt(float64(total-done) / float64(speed))))
	}
	metadata := IsMetadata(item)
	name := DeriveName(item)
	if metadata {
		// Shown as the torrent it is fetching, not aria2's internal name.
		if len(name) > len(MetadataPrefix) {
			if n := strings.TrimSpace(name[len(MetadataPrefix):]); n != "" {
				name = n
			}
		}
	}
	progress := 0.0
	if total != 0 {
		progress = pyx.Round(float64(done)/float64(total)*100, 2)
	}
	path := ""
	if len(files) > 0 && pyx.Truthy(pyx.M(files[0])["path"]) {
		path = pyx.Str(pyx.M(files[0])["path"])
	}
	firstURI := ""
outer:
	for _, f := range files {
		for _, u := range pyx.L(pyx.M(f)["uris"]) {
			if uri := pyx.M(u)["uri"]; pyx.Truthy(uri) {
				firstURI = pyx.Str(uri)
				break outer
			}
		}
	}
	followedBy := []string{}
	for _, g := range pyx.L(item["followedBy"]) {
		followedBy = append(followedBy, pyx.Str(g))
	}
	status := "unknown"
	if v := item["status"]; v != nil {
		status = pyx.Str(v)
	}
	return &Row{
		GID:           pyx.StrOr(item["gid"], ""),
		Engine:        EngineAria2,
		Status:        status,
		Name:          name,
		IsMetadata:    metadata,
		Total:         total,
		Completed:     done,
		Uploaded:      toInt(item["uploadLength"]),
		Progress:      progress,
		DownloadSpeed: speed,
		UploadSpeed:   toInt(item["uploadSpeed"]),
		Connections:   toInt(item["connections"]),
		NumSeeders:    toInt(item["numSeeders"]),
		Seeder:        item["seeder"] == "true",
		Dir:           pyx.StrOr(item["dir"], ""),
		ETA:           eta,
		NumFiles:      len(files),
		Aria2: &Aria2Info{
			VerifiedLength: toInt(item["verifiedLength"]),
			VerifyPending:  item["verifyIntegrityPending"] == "true",
		},
		NumPieces:    toInt(item["numPieces"]),
		PieceLength:  toInt(item["pieceLength"]),
		IsTorrent:    pyx.Truthy(item["bittorrent"]),
		InfoHash:     pyx.StrOr(item["infoHash"], ""),
		ErrorCode:    optStr(item["errorCode"]),
		ErrorMessage: optStr(item["errorMessage"]),
		Following:    optStr(item["following"]),
		FollowedBy:   followedBy,
		Path:         path,
		FirstURI:     firstURI,
	}
}

// Rows is snapshot["downloads"].
func Rows(snapshot map[string]any) []*Row {
	rows, _ := snapshot["downloads"].([]*Row)
	return rows
}

// Aria2Only is the snapshot as aria2 alone sees it: no other engine's rows.
func Aria2Only(snapshot map[string]any) map[string]any {
	out := pyx.CopyShallow(snapshot)
	rows := []*Row{}
	for _, r := range Rows(snapshot) {
		if r.Engine == EngineAria2 {
			rows = append(rows, r)
		}
	}
	out["downloads"] = rows
	return out
}

// Message is one stream frame.
type Message struct {
	Type string
	Data any
}

// Store holds the latest snapshot, a rolling event log and the stream
// subscribers.
type Store struct {
	mu        sync.RWMutex
	snapshot  map[string]any
	events    []map[string]any // newest first
	maxEvents int
	nextID    int64
	subs      map[chan Message]struct{}

	capMu sync.Mutex
	// CapturedAt is when the browser last handed over a download.
	capturedAt float64
}

// NewStore makes a store.
func NewStore(maxEvents int) *Store {
	if maxEvents <= 0 {
		maxEvents = 500
	}
	return &Store{
		snapshot: map[string]any{
			"ts": 0.0, "downloads": []*Row{}, "global": map[string]any{},
			"counts": map[string]any{}, "aria2": map[string]any{}, "rules": map[string]any{},
		},
		maxEvents: maxEvents,
		subs:      map[chan Message]struct{}{},
	}
}

// CapturedAt / SetCapturedAt.
func (s *Store) CapturedAt() float64     { s.capMu.Lock(); defer s.capMu.Unlock(); return s.capturedAt }
func (s *Store) SetCapturedAt(t float64) { s.capMu.Lock(); s.capturedAt = t; s.capMu.Unlock() }

// Subscribe returns a frame channel (32 deep; a slow client drops the oldest).
func (s *Store) Subscribe() chan Message {
	ch := make(chan Message, 32)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	return ch
}

// Unsubscribe drops a channel.
func (s *Store) Unsubscribe(ch chan Message) {
	s.mu.Lock()
	delete(s.subs, ch)
	s.mu.Unlock()
}

// HasSubscribers: is any UI watching the stream right now?
func (s *Store) HasSubscribers() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.subs) > 0
}

// Publish fans a frame out.
func (s *Store) Publish(m Message) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for ch := range s.subs {
		for {
			select {
			case ch <- m:
			default:
				select { // full: drop the oldest frame and retry
				case <-ch:
				default:
				}
				continue
			}
			break
		}
	}
}

// AddEvent logs an event and publishes it.
func (s *Store) AddEvent(level, message string, extra map[string]any) map[string]any {
	s.mu.Lock()
	s.nextID++
	ev := map[string]any{"id": s.nextID, "ts": Now(), "level": level, "message": message}
	for k, v := range extra {
		ev[k] = v
	}
	s.events = append([]map[string]any{ev}, s.events...)
	if len(s.events) > s.maxEvents {
		s.events = s.events[:s.maxEvents]
	}
	s.mu.Unlock()
	s.Publish(Message{Type: "event", Data: ev})
	return ev
}

// EventList is the newest events first.
func (s *Store) EventList(limit int) []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit > len(s.events) {
		limit = len(s.events)
	}
	if limit < 0 {
		limit = 0
	}
	return append([]map[string]any{}, s.events[:limit]...)
}

// Snapshot is the latest snapshot. Treat it as read-only.
func (s *Store) Snapshot() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshot
}

// SetSnapshot replaces the snapshot and publishes it.
func (s *Store) SetSnapshot(snap map[string]any) {
	s.mu.Lock()
	s.snapshot = snap
	s.mu.Unlock()
	s.Publish(Message{Type: "state", Data: snap})
}

// Rules is what the poller needs from the rule engine.
type Rules interface {
	Evaluate(ctx context.Context, snapshot map[string]any, dt float64)
	PublicState() map[string]any
}

// Session is the session pause.
type Session interface {
	Paused() bool
	Enforce(ctx context.Context, rows []*Row, othersSeen bool)
}

// Source is another engine's downloads (qBittorrent): rows and transfer info,
// ok=false while unavailable.
type Source func(ctx context.Context) (rows []*Row, transfer map[string]any, ok bool)

// Status is the supervisor's status.
type Status interface{ Status() map[string]any }

type sample struct {
	ts   float64
	done int64
}

// Extra is a named snapshot section provider.
type Extra struct {
	Name string
	Fn   func() (any, error)
}

// Poller polls aria2 on an interval and drives the rule engine.
type Poller struct {
	rpc          *aria2.Client
	store        *Store
	supervisor   Status
	rules        Rules
	Interval     float64
	IdleInterval float64

	progress map[string][]sample

	mu            sync.Mutex
	extras        []Extra
	observers     []func(map[string]any)
	sources       []Source
	remoteSources []func() []*Row
	session       Session

	wake      chan struct{}
	failCount int
	idle      bool
	cancel    context.CancelFunc
	done      chan struct{}
}

// NewPoller wires a poller.
func NewPoller(rpc *aria2.Client, store *Store, sup Status, rules Rules, interval, idle float64) *Poller {
	interval = math.Max(0.25, interval)
	return &Poller{rpc: rpc, store: store, supervisor: sup, rules: rules,
		Interval: interval, IdleInterval: math.Max(interval, idle),
		progress: map[string][]sample{}, wake: make(chan struct{}, 1)}
}

// AddExtra adds a named snapshot section (replacing one of the same name).
func (p *Poller) AddExtra(name string, fn func() (any, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, e := range p.extras {
		if e.Name == name {
			p.extras[i].Fn = fn
			return
		}
	}
	p.extras = append(p.extras, Extra{name, fn})
}

// AddObserver is handed each finished snapshot.
func (p *Poller) AddObserver(fn func(map[string]any)) {
	p.mu.Lock()
	p.observers = append(p.observers, fn)
	p.mu.Unlock()
}

// AddSource adds another engine.
func (p *Poller) AddSource(fn Source) { p.mu.Lock(); p.sources = append(p.sources, fn); p.mu.Unlock() }

// AddRemoteSource adds downloads running elsewhere (the phone).
func (p *Poller) AddRemoteSource(fn func() []*Row) {
	p.mu.Lock()
	p.remoteSources = append(p.remoteSources, fn)
	p.mu.Unlock()
}

// SetSession installs the session pause.
func (p *Poller) SetSession(s Session) { p.mu.Lock(); p.session = s; p.mu.Unlock() }

// Start runs the loop.
func (p *Poller) Start() {
	if p.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		p.run(ctx)
	}()
}

// Stop ends the loop.
func (p *Poller) Stop() {
	if p.cancel == nil {
		return
	}
	p.cancel()
	<-p.done
	p.cancel = nil
}

// Poke forces an immediate refresh (after a mutating command).
func (p *Poller) Poke() {
	p.mu.Lock()
	p.idle = false
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// CurrentInterval in seconds.
func (p *Poller) CurrentInterval() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.idle {
		return p.IdleInterval
	}
	return p.Interval
}

func (p *Poller) isIdle(snap map[string]any) bool {
	if p.store.HasSubscribers() {
		return false
	}
	c := pyx.M(snap["counts"])
	return toInt(c["active"])+toInt(c["waiting"])+toInt(c["paused"]) == 0
}

func (p *Poller) sessionPaused() bool {
	p.mu.Lock()
	s := p.session
	p.mu.Unlock()
	return s != nil && s.Paused()
}

func (p *Poller) run(ctx context.Context) {
	last := time.Now()
	for {
		now := time.Now()
		dt := now.Sub(last).Seconds()
		last = now
		p.tick(ctx, dt)
		t := time.NewTimer(time.Duration(p.CurrentInterval() * float64(time.Second)))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-p.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

func (p *Poller) tick(ctx context.Context, dt float64) {
	defer func() {
		if r := recover(); r != nil {
			p.failed(pyx.Str(r))
		}
	}()
	snap, err := p.PollOnce(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		p.failed(err.Error())
		return
	}
	if snap == nil {
		return
	}
	// Rules act through aria2's RPC, so they judge aria2's rows only. A
	// paused session has every download at 0 B/s on purpose.
	if p.rules != nil {
		if !p.sessionPaused() {
			p.rules.Evaluate(ctx, Aria2Only(snap), dt)
		}
		snap["rules"] = p.rules.PublicState()
	}
	p.mu.Lock()
	extras := append([]Extra{}, p.extras...)
	observers := append([]func(map[string]any){}, p.observers...)
	p.mu.Unlock()
	for _, e := range extras {
		v, err := safeExtra(e.Fn)
		if err != nil {
			snap[e.Name] = map[string]any{"error": err.Error()}
		} else {
			snap[e.Name] = v
		}
	}
	for _, obs := range observers {
		if err := safeObserve(obs, snap); err != nil {
			p.store.AddEvent("error", "Observer failed: "+err.Error(), nil)
		}
	}
	p.store.SetSnapshot(snap)
	idle := p.isIdle(snap)
	p.mu.Lock()
	p.idle = idle
	p.mu.Unlock()
}

func safeExtra(fn func() (any, error)) (v any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &panicErr{r}
		}
	}()
	return fn()
}

func safeObserve(fn func(map[string]any), snap map[string]any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &panicErr{r}
		}
	}()
	fn(snap)
	return nil
}

type panicErr struct{ v any }

func (e *panicErr) Error() string { return pyx.Str(e.v) }

func (p *Poller) failed(msg string) {
	p.failCount++
	if p.failCount == 1 || p.failCount == 5 || p.failCount%30 == 0 {
		p.store.AddEvent("error", "Poll failed: "+msg, nil)
	}
	// The downloads cannot be refreshed, but whether aria2c is up (and why
	// not) can.
	stale := pyx.CopyShallow(p.store.Snapshot())
	stale["ts"] = Now()
	stale["aria2"] = p.supervisor.Status()
	p.store.SetSnapshot(stale)
}

// measureSpeed adds measuredSpeed: bytes actually written, over a short
// window of several samples (aria2 completes data in piece-sized chunks).
func (p *Poller) measureSpeed(row *Row, now float64) {
	samples := p.progress[row.GID]
	row.Measured, row.MeasuredSpeed = true, nil
	done := row.Completed
	if len(samples) > 0 {
		oldest := samples[0]
		elapsed := now - oldest.ts
		delta := done - oldest.done
		if delta < 0 {
			samples = samples[:0] // restarted or truncated
		} else if elapsed >= MinSpeedWindow {
			row.MeasuredSpeed = Ptr(int64(float64(delta) / elapsed))
		}
	}
	samples = append(samples, sample{now, done})
	if len(samples) > SpeedSamples {
		samples = samples[len(samples)-SpeedSamples:]
	}
	p.progress[row.GID] = samples
}

func statusKeys() []any {
	out := make([]any, len(aria2.StatusKeys))
	for i, k := range aria2.StatusKeys {
		out[i] = k
	}
	return out
}

// PollOnce builds one snapshot.
func (p *Poller) PollOnce(ctx context.Context) (map[string]any, error) {
	keys := statusKeys()
	results, err := p.rpc.Multicall(ctx, []aria2.MC{
		{Method: "aria2.tellActive", Params: []any{keys}},
		{Method: "aria2.tellWaiting", Params: []any{0, 1000, keys}},
		{Method: "aria2.tellStopped", Params: []any{0, 1000, keys}},
		{Method: "aria2.getGlobalStat", Params: []any{}},
	})
	if err != nil {
		return nil, err
	}
	p.failCount = 0
	for len(results) < 4 {
		results = append(results, nil)
	}
	active, waiting, stopped := pyx.L(results[0]), pyx.L(results[1]), pyx.L(results[2])
	stat := pyx.M(results[3])
	now := Now()
	downloads := []*Row{}
	for bi, bucket := range [][]any{active, waiting, stopped} {
		for offset, item := range bucket {
			row := Normalize(pyx.M(item))
			if bi == 1 {
				row.QueuePosition = Ptr(int64(offset))
			}
			p.measureSpeed(row, now)
			downloads = append(downloads, row)
		}
	}
	p.mu.Lock()
	sources := append([]Source{}, p.sources...)
	remotes := append([]func() []*Row{}, p.remoteSources...)
	session := p.session
	p.mu.Unlock()
	var extraUp int64
	othersSeen := false
	for _, src := range sources {
		rows, transfer, ok := src(ctx)
		if !ok {
			continue
		}
		othersSeen = true
		for _, row := range rows {
			p.measureSpeed(row, now)
			downloads = append(downloads, row)
		}
		extraUp += toInt(transfer["up_info_speed"])
	}
	// One speed per download, and the total as their sum.
	var downTotal int64
	for _, row := range downloads {
		sp := ShownSpeed(row)
		row.Speed = sp
		left := row.Total - row.Completed
		if row.Status == StatusActive {
			downTotal += sp
			if sp > 0 && left > 0 {
				row.SetETA(int64(pyx.RoundInt(float64(left) / float64(sp))))
			} else {
				row.ETA = nil
			}
		}
	}
	if session != nil && session.Paused() {
		// Halted, but each download keeps the status it had.
		session.Enforce(ctx, downloads, othersSeen)
		downTotal = 0
		for _, row := range downloads {
			if row.Status == StatusActive {
				downTotal += row.Speed
			}
		}
		extraUp = 0
		stat = pyx.CopyShallow(stat)
		stat["uploadSpeed"] = int64(0)
	}
	for _, src := range remotes {
		rows := safeRows(src)
		for _, row := range rows {
			row.Speed = row.DownloadSpeed
			downloads = append(downloads, row)
		}
	}
	// Forget downloads that have gone away.
	live := map[string]bool{}
	for _, d := range downloads {
		if d.GID != "" {
			live[d.GID] = true
		}
	}
	for gid := range p.progress {
		if !live[gid] {
			delete(p.progress, gid)
		}
	}
	// A finished download's file can be moved or deleted behind our back.
	for _, row := range downloads {
		if row.Path != "" && !row.IsMetadata && (row.Is(StatusComplete) || row.Is(StatusError)) {
			_, err := os.Stat(row.Path)
			row.FileExists = Ptr(err == nil)
		}
	}
	rowsIn := func(statuses ...string) int {
		n := 0
		for _, d := range downloads {
			for _, s := range statuses {
				if d.Status == s {
					n++
					break
				}
			}
		}
		return n
	}
	// Seeding torrents read as active; the front-ends keep them out of
	// "N downloading" and the overall progress.
	seeding := 0
	for _, d := range downloads {
		if d.Is(StatusActive) && d.Seeder {
			seeding++
		}
	}
	othersStopped := 0
	for _, d := range downloads {
		if d.Engine != EngineAria2 && (d.Is(StatusComplete) || d.Is(StatusError)) {
			othersStopped++
		}
	}
	counts := map[string]any{
		"active":   rowsIn("active"),
		"seeding":  seeding,
		"waiting":  rowsIn("waiting"),
		"paused":   rowsIn("paused"),
		"stopped":  len(stopped) + othersStopped,
		"error":    rowsIn("error"),
		"complete": rowsIn("complete"),
		"total":    len(downloads),
	}
	return map[string]any{
		"ts":        Now(),
		"downloads": downloads,
		"global": map[string]any{
			"downloadSpeed":   downTotal,
			"uploadSpeed":     toInt(stat["uploadSpeed"]) + extraUp,
			"numActive":       toInt(stat["numActive"]),
			"numWaiting":      toInt(stat["numWaiting"]),
			"numStopped":      toInt(stat["numStopped"]),
			"numStoppedTotal": toInt(stat["numStoppedTotal"]),
		},
		"counts": counts,
		"aria2":  p.supervisor.Status(),
		"rules":  map[string]any{},
	}, nil
}

func safeRows(fn func() []*Row) (rows []*Row) {
	defer func() {
		if recover() != nil {
			rows = nil
		}
	}()
	return fn()
}
