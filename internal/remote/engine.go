package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// Engine constants.
const (
	Prefix      = "rm-"
	EngineName  = "remote"
	PairTimeout = 120 * time.Second
	SaveDelay   = 2 * time.Second
)

// AppVersion goes in the hello; set by the app.
var AppVersion = ""

// Status maps the agent's job status to the row status the UIs know.
var Status = map[string]string{"queued": "waiting", "waiting_network": "waiting", "active": "active",
	"paused": "paused", "done": "complete", "error": "error"}

// Error is a failure with an HTTP status for the API.
type Error struct {
	Message string
	Status  int
}

func (e *Error) Error() string { return e.Message }

func rerr(status int, format string, a ...any) *Error {
	return &Error{fmt.Sprintf(format, a...), status}
}

// IsGID: a phone download's gid.
func IsGID(gid string) bool { return strings.HasPrefix(gid, Prefix) }

// JobOf is the job id in a gid.
func JobOf(gid string) string { return strings.TrimPrefix(gid, Prefix) }

// PairLink is a parsed adm-pair link.
type PairLink struct {
	PK                            []byte
	Lan, Relay, Token, Code, Name string
}

// ParsePairLink reads adm-pair:1?id=..&pk=..&lan=..&relay=..&token=..&code=.. (§6).
func ParsePairLink(text string) (*PairLink, error) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "adm-pair:") {
		return nil, rerr(400, "not a pairing link (adm-pair:…)")
	}
	rest := text[len("adm-pair:"):]
	pathPart, rawQuery, _ := strings.Cut(rest, "?")
	if i := strings.IndexByte(rawQuery, '#'); i >= 0 {
		rawQuery = rawQuery[:i]
	}
	if i := strings.IndexByte(pathPart, '#'); i >= 0 {
		pathPart = pathPart[:i]
	}
	if pathPart != "1" && pathPart != "" && !strings.HasPrefix(text, "adm-pair:1") {
		return nil, rerr(400, "unsupported pairing link version")
	}
	query := map[string]string{}
	for _, part := range strings.FieldsFunc(rawQuery, func(r rune) bool { return r == '&' }) {
		k, v, ok := strings.Cut(part, "=")
		if !ok || v == "" {
			continue // parse_qs drops blank values
		}
		k, err1 := url.QueryUnescape(k)
		v, err2 := url.QueryUnescape(v)
		if err1 != nil || err2 != nil {
			continue
		}
		if _, seen := query[k]; !seen {
			query[k] = v
		}
	}
	raw, ok := query["pk"]
	if !ok {
		return nil, rerr(400, "the pairing link has no valid key")
	}
	raw = strings.TrimRight(raw, "=")
	pk, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(pk) != 32 {
		return nil, rerr(400, "the pairing link has no valid key")
	}
	if query["id"] != "" && query["id"] != DeviceID(pk) {
		return nil, rerr(400, "the pairing link's id does not match its key")
	}
	if query["code"] == "" {
		return nil, rerr(400, "the pairing link has no code")
	}
	if query["lan"] == "" && query["relay"] == "" {
		return nil, rerr(400, "the pairing link gives no way to reach the phone")
	}
	return &PairLink{PK: pk, Lan: query["lan"], Relay: query["relay"], Token: query["token"], Code: query["code"], Name: query["name"]}, nil
}

// ordered is a dict that keeps insertion order.
type ordered struct {
	keys []string
	m    map[string]map[string]any
}

func newOrdered() *ordered { return &ordered{m: map[string]map[string]any{}} }

func (o *ordered) get(k string) (map[string]any, bool) { v, ok := o.m[k]; return v, ok }
func (o *ordered) set(k string, v map[string]any) {
	if _, ok := o.m[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.m[k] = v
}
func (o *ordered) pop(k string) (map[string]any, bool) {
	v, ok := o.m[k]
	if !ok {
		return nil, false
	}
	delete(o.m, k)
	for i, key := range o.keys {
		if key == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
	return v, true
}

func (o *ordered) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(Dumps(o.m[k]))
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// decodeOrdered reads a JSON object of objects, in order.
func decodeOrdered(raw json.RawMessage) (*ordered, error) {
	o := newOrdered()
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return o, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("not an object")
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		m, ok := pyx.Plain(v).(map[string]any)
		if !ok {
			m = map[string]any{}
		}
		o.set(kt.(string), m)
	}
	return o, nil
}

// Device is one phone.
type Device struct {
	ID       string
	PK       []byte
	Name     string
	Channel  *Channel
	Lan      string
	Relay    string
	Token    string
	Paired   bool
	PairedAt any
	LastSeen any
	Agent    map[string]any
	Jobs     *ordered
	Pending  *ordered
	Copied   map[string]string
	Removing map[string]bool
	Link     *Link
	PairCode string
	waiter   chan error
	PairEnv  map[string]any
	Err      string
}

type planItem struct {
	file string
	dest string
}

type copyJob struct {
	jobID   string
	final   string
	part    string
	offset  int64
	sha     hash.Hash
	fh      *os.File
	started float64
	heard   float64 // when the phone last sent some of it
	file    *string
	rest    []planItem
	done    int
	err     error // writing it here failed
	short   bool  // not all of the download is in the plan
	unsure  bool  // a file came without its checksum
}

// EventFunc reports to the event log.
type EventFunc func(level, msg string, extra map[string]any)

// Engine is the phone as a download engine.
type Engine struct {
	cfg     *config.Config
	dir     string
	onEvent EventFunc
	Poke    func()
	// OnCopied hears of every download copied back whole and checked (set by
	// the app before Start).
	OnCopied func(dl *state.Row)
	// FolderFor is the folder a normal download of this file name goes to (set
	// by the app; nil: the download folder).
	FolderFor func(name string) string

	mu        sync.Mutex
	Me        *Identity
	devices   map[string]*Device
	devOrder  []string
	copies    map[string]*copyJob
	hubs      map[[2]string]*RelayHub
	saveTimer *time.Timer
	started   bool
	stopWatch chan struct{}
	failed    map[string]float64 // job id -> when its copy last failed
	Join      *JoinDesk
}

// NewEngine with its state under stateDir/remote.
func NewEngine(cfg *config.Config, stateDir string, onEvent EventFunc, poke func()) *Engine {
	if onEvent == nil {
		onEvent = func(string, string, map[string]any) {}
	}
	if poke == nil {
		poke = func() {}
	}
	e := &Engine{cfg: cfg, dir: filepath.Join(stateDir, "remote"), onEvent: onEvent, Poke: poke,
		devices: map[string]*Device{}, copies: map[string]*copyJob{}, failed: map[string]float64{}, hubs: map[[2]string]*RelayHub{}}
	e.Join = newJoinDesk(e)
	return e
}

func (e *Engine) event(level, msg string) { e.onEvent(level, msg, nil) }

// Enabled: remote.enabled.
func (e *Engine) Enabled() bool { return e.cfg.View().Remote.Enabled }

// AutoCopy: remote.auto_copy.
func (e *Engine) AutoCopy() bool { return e.cfg.View().Remote.AutoCopy }

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return config.Expand(p)
	}
	return p
}

// CopyDir is where copies back land.
func (e *Engine) CopyDir() string {
	view := e.cfg.View()
	s := view.Remote.CopyDir
	if s == "" {
		s = view.Aria2.Dir()
	}
	if s == "" {
		s = filepath.Join(config.Expand("~"), "Downloads")
	}
	return filepath.Clean(expandUser(s))
}

// Started: running (enabled at start).
func (e *Engine) Started() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.started
}

// Start loads the identity and devices and connects.
func (e *Engine) Start() error {
	if !e.Enabled() {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return nil
	}
	me, err := LoadOrCreateIdentity(filepath.Join(e.dir, "identity.key"))
	if err != nil {
		return err
	}
	e.started = true
	e.Me = me
	e.load()
	for _, id := range e.devOrder {
		e.startLink(e.devices[id])
	}
	e.stopWatch = make(chan struct{})
	go e.watchMissing(e.stopWatch)
	return nil
}

// Stop everything.
func (e *Engine) Stop() {
	e.Join.Stop("cancelled")
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, id := range e.devOrder {
		if d := e.devices[id]; d.Link != nil {
			d.Link.Stop()
		}
	}
	for k, h := range e.hubs {
		h.Stop()
		delete(e.hubs, k)
	}
	for k, c := range e.copies {
		if c.fh != nil {
			c.fh.Close()
		}
		delete(e.copies, k)
	}
	if e.saveTimer != nil {
		e.saveTimer.Stop()
	}
	if e.stopWatch != nil {
		close(e.stopWatch)
		e.stopWatch = nil
	}
	if e.started {
		_ = e.save()
	}
}

// Hub is this computer's connection to a relay, made once and shared.
func (e *Engine) Hub(u, token string) *RelayHub {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hubLocked(u, token)
}

func (e *Engine) hubLocked(u, token string) *RelayHub {
	key := [2]string{u, token}
	h, ok := e.hubs[key]
	if !ok {
		h = NewRelayHub(e.Me, u, token)
		h.OnChange = e.Poke
		e.hubs[key] = h
	}
	return h
}

// DropIdleHubs stops relay connections nothing uses.
func (e *Engine) DropIdleHubs() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dropIdleHubs()
}

func (e *Engine) dropIdleHubs() {
	for k, h := range e.hubs {
		if !h.Wanted() {
			delete(e.hubs, k)
			h.Stop()
		}
	}
}

func (e *Engine) startLink(dev *Device) {
	var hub *RelayHub
	if dev.Relay != "" {
		hub = e.hubLocked(dev.Relay, dev.Token)
	}
	d := dev
	dev.Link = NewLink(e.Me, dev.ID, dev.Lan, hub,
		func(env map[string]any, via string) { e.onEnv(d, env, via) },
		func(via string) {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.devices[d.ID] == d {
				e.onUp(d, via)
			}
		},
		e.Poke)
	dev.Link.Start()
}

// ---- persistence

func (e *Engine) stateFile() string { return filepath.Join(e.dir, "state.json") }

type savedDevice struct {
	PK       string          `json:"pk"`
	Name     any             `json:"name"`
	Lan      any             `json:"lan"`
	Relay    any             `json:"relay"`
	Token    any             `json:"token"`
	PairedAt any             `json:"pairedAt"`
	LastSeen any             `json:"lastSeen"`
	Agent    any             `json:"agent"`
	Jobs     json.RawMessage `json:"jobs"`
	Pending  json.RawMessage `json:"pending"`
	Copied   any             `json:"copied"`
	Channel  any             `json:"channel"`
}

func strOr(v any, def string) string {
	if v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		return s
	}
	return pyx.Str(v)
}

func (e *Engine) load() {
	raw, err := os.ReadFile(e.stateFile())
	if err != nil {
		return
	}
	var data struct {
		Devices []json.RawMessage `json:"devices"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return
	}
	for _, rd := range data.Devices {
		var sd savedDevice
		dec := json.NewDecoder(bytes.NewReader(rd))
		dec.UseNumber()
		if dec.Decode(&sd) != nil || sd.PK == "" {
			continue
		}
		pk, err := UnB64(sd.PK)
		if err != nil || len(pk) != 32 {
			continue
		}
		var ch *Channel
		if chm, ok := pyx.Plain(sd.Channel).(map[string]any); ok && len(chm) > 0 {
			ch, err = ChannelFromDict(e.Me, chm)
		} else {
			ch, err = NewChannel(e.Me, pk)
		}
		if err != nil {
			continue
		}
		jobs, err1 := decodeOrdered(sd.Jobs)
		pending, err2 := decodeOrdered(sd.Pending)
		if err1 != nil || err2 != nil {
			continue
		}
		agent, _ := pyx.Plain(sd.Agent).(map[string]any)
		if agent == nil {
			agent = map[string]any{}
		}
		copied := map[string]string{}
		if cm, ok := sd.Copied.(map[string]any); ok {
			for k, v := range cm {
				copied[k] = pyx.Str(v)
			}
		}
		pairedAt := pyx.Plain(sd.PairedAt)
		if pairedAt == nil {
			pairedAt = int64(0)
		}
		lastSeen := pyx.Plain(sd.LastSeen)
		if lastSeen == nil {
			lastSeen = int64(0)
		}
		dev := &Device{ID: DeviceID(pk), PK: pk, Name: strOr(sd.Name, ""), Channel: ch,
			Lan: strOr(sd.Lan, ""), Relay: strOr(sd.Relay, ""), Token: strOr(sd.Token, ""), Paired: true,
			PairedAt: pairedAt, LastSeen: lastSeen, Agent: agent, Jobs: jobs, Pending: pending,
			Copied: copied, Removing: map[string]bool{}}
		e.putDevice(dev)
	}
}

func (e *Engine) putDevice(d *Device) {
	if _, ok := e.devices[d.ID]; !ok {
		e.devOrder = append(e.devOrder, d.ID)
	}
	e.devices[d.ID] = d
}

func (e *Engine) popDevice(id string) {
	if _, ok := e.devices[id]; !ok {
		return
	}
	delete(e.devices, id)
	for i, k := range e.devOrder {
		if k == id {
			e.devOrder = append(e.devOrder[:i:i], e.devOrder[i+1:]...)
			break
		}
	}
}

func (e *Engine) save() error {
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		return err
	}
	devs := []any{}
	for _, id := range e.devOrder {
		d := e.devices[id]
		if !d.Paired {
			continue
		}
		devs = append(devs, map[string]any{"pk": B64(d.PK), "name": d.Name, "lan": d.Lan, "relay": d.Relay,
			"token": d.Token, "pairedAt": d.PairedAt, "lastSeen": d.LastSeen, "agent": d.Agent,
			"jobs": d.Jobs, "pending": d.Pending, "copied": d.Copied, "channel": d.Channel.ToDict()})
	}
	tmp := strings.TrimSuffix(e.stateFile(), ".json") + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(Dumps(map[string]any{"devices": devs}))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.Rename(tmp, e.stateFile())
}

func (e *Engine) dirty() {
	if e.saveTimer != nil {
		return
	}
	e.saveTimer = time.AfterFunc(SaveDelay, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.saveTimer = nil
		_ = e.save()
	})
}

// ---- sending (engine lock held)

func (e *Engine) send(dev *Device, kind string, body map[string]any, eph, withPK bool) string {
	env := dev.Channel.Send(kind, body, eph, withPK)
	if !eph {
		e.dirty()
	}
	if dev.Link == nil {
		return ""
	}
	return dev.Link.Send(env)
}

func (e *Engine) onUp(dev *Device, via string) {
	if !dev.Paired {
		if dev.PairCode != "" {
			e.sendPairRequest(dev)
		}
		return
	}
	e.send(dev, "hello", e.hello(), true, false)
	for _, env := range dev.Channel.Resend() {
		dev.Link.Send(env)
	}
	e.send(dev, "sync.request", map[string]any{"since_rev": int64(0)}, true, false)
	if via == LAN {
		e.resumeCopies(dev, false)
		e.autoCopy(dev)
	}
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

func (e *Engine) hello() map[string]any {
	return map[string]any{"name": hostname(), "app": "aria-download-manager", "version": AppVersion,
		"role": "manager", "features": []any{"jobs", "copy"}}
}

func (e *Engine) sendPairRequest(dev *Device) {
	if dev.PairEnv == nil {
		dev.PairEnv = dev.Channel.Send("pair.request", map[string]any{"pk": B64(e.Me.PK), "name": hostname(), "code": dev.PairCode}, false, true)
	}
	dev.Link.Send(dev.PairEnv)
}

// ---- receiving

func (e *Engine) onEnv(dev *Device, env map[string]any, via string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.devices[dev.ID] != dev {
		return
	}
	ready, acks, err := dev.Channel.Receive(env)
	if err != nil {
		dev.Err = err.Error()
		return
	}
	for _, ack := range acks {
		dev.Link.Send(ack)
	}
	if dev.Channel.Stalled() {
		ready = append(ready, dev.Channel.SkipGap()...)
		e.send(dev, "sync.request", map[string]any{"since_rev": int64(0)}, true, false)
	}
	dev.LastSeen = now()
	for _, p := range ready {
		e.handle(dev, p["type"].(string), p["body"].(map[string]any), via)
	}
	e.dirty()
	go e.Poke()
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func (e *Engine) handle(dev *Device, kind string, body map[string]any, via string) {
	switch {
	case kind == "pair.accept":
		dev.Paired = true
		dev.PairedAt = now()
		dev.PairCode = ""
		dev.PairEnv = nil
		if pyx.Truthy(body["name"]) {
			dev.Name = pyx.Str(body["name"])
		}
		if dev.waiter != nil {
			select {
			case dev.waiter <- nil:
			default:
			}
		}
		_ = e.save()
		e.onUp(dev, via)
		return
	case kind == "pair.reject":
		if dev.waiter != nil {
			reason := "no reason"
			if pyx.Truthy(body["reason"]) {
				reason = pyx.Str(body["reason"])
			}
			select {
			case dev.waiter <- rerr(400, "the phone refused: %s", reason):
			default:
			}
		}
		return
	case !dev.Paired:
		return
	}
	switch kind {
	case "pair.revoke":
		e.event("warn", fmt.Sprintf("%s unpaired itself from this computer", orStr(dev.Name, dev.ID)))
		e.forget(dev)
	case "hello":
		if pyx.Truthy(body["name"]) {
			dev.Name = pyx.Str(body["name"])
		}
		for _, k := range []string{"version", "features", "free_bytes", "network"} {
			if v, ok := body[k]; ok {
				dev.Agent[k] = v
			}
		}
		if pyx.Truthy(body["lan"]) {
			dev.Lan = pyx.Str(body["lan"])
			dev.Link.SetLan(dev.Lan)
		}
	case "sync.snapshot":
		jobs := newOrdered()
		for _, j := range pyx.L(body["jobs"]) {
			if jm, ok := j.(map[string]any); ok && pyx.Truthy(jm["job_id"]) {
				jobs.set(pyx.Str(jm["job_id"]), jm)
			}
		}
		dev.Jobs = jobs
		for _, id := range append([]string{}, dev.Pending.keys...) {
			if _, ok := jobs.get(id); ok {
				dev.Pending.pop(id)
			}
		}
		for id := range dev.Removing {
			if _, ok := jobs.get(id); !ok {
				delete(dev.Removing, id)
			}
		}
		for k, v := range pyx.M(body["agent"]) {
			dev.Agent[k] = v
		}
		if via == LAN {
			e.autoCopy(dev)
		}
	case "job.accepted":
		dev.Pending.pop(pyx.Str(body["job_id"]))
	case "job.rejected":
		job, _ := dev.Pending.pop(pyx.Str(body["job_id"]))
		name := job["name"]
		if !pyx.Truthy(name) {
			name = job["url"]
			if name == nil {
				name = ""
			}
		}
		e.event("error", fmt.Sprintf("%s: refused %s: %s", dev.Name, pyx.Str(name), pyx.Str(orAny(body["message"], body["code"]))))
	case "job.state":
		if !pyx.Truthy(body["job_id"]) {
			return
		}
		id := pyx.Str(body["job_id"])
		prev, _ := dev.Jobs.get(id)
		before := prev["status"]
		dev.Jobs.set(id, body)
		dev.Pending.pop(id)
		name := body["name"]
		if name == nil {
			name = ""
		}
		if body["status"] == "done" && before != "done" {
			e.event("info", fmt.Sprintf("%s: finished %s", dev.Name, pyx.Str(name)))
			if via == LAN {
				e.autoCopy(dev)
			}
		} else if body["status"] == "error" && before != "error" {
			errm := pyx.M(orAny(body["error"], map[string]any{}))
			e.event("error", fmt.Sprintf("%s: %s: %s", dev.Name, pyx.Str(name), pyx.Str(orAny(errm["message"], errm["code"]))))
		}
	case "job.progress":
		if job, ok := dev.Jobs.get(pyx.Str(body["job_id"])); ok {
			for _, k := range []string{"done", "total", "speed", "eta", "conns"} {
				if v, ok := body[k]; ok {
					job[k] = v
				}
			}
		}
	case "job.removed":
		id := pyx.Str(body["job_id"])
		dev.Jobs.pop(id)
		dev.Pending.pop(id)
		delete(dev.Removing, id)
	case "error":
		// A command for a download that went meanwhile (the phone deletes copied
		// ones itself when set to): it is gone, as asked.
		if id := pyx.Str(body["message"]); body["code"] == "unknown_job" && dev.Copied[id] != "" {
			delete(dev.Removing, id)
			return
		}
		e.event("warn", fmt.Sprintf("%s: %s", dev.Name, pyx.Str(orAny(body["message"], body["code"]))))
	case "file.chunk":
		e.onChunk(dev, body)
	case "file.end":
		e.onEnd(dev, body)
	}
}

func orAny(a, b any) any {
	if pyx.Truthy(a) {
		return a
	}
	return b
}

func orStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---- pairing

// Pair with the phone behind an adm-pair link; waits for its answer.
func (e *Engine) Pair(linkText string) (map[string]any, error) {
	e.mu.Lock()
	if !e.started {
		e.mu.Unlock()
		return nil, rerr(409, "remote downloads are off (remote.enabled)")
	}
	info, err := ParsePairLink(linkText)
	if err != nil {
		e.mu.Unlock()
		return nil, err
	}
	devID := DeviceID(info.PK)
	if old, ok := e.devices[devID]; ok {
		if old.Paired {
			e.mu.Unlock()
			return nil, rerr(409, "already paired with %s", orStr(old.Name, devID))
		}
		e.forget(old)
	}
	ch, err := NewChannel(e.Me, info.PK)
	if err != nil {
		e.mu.Unlock()
		return nil, rerr(400, "the pairing link has no valid key")
	}
	dev := &Device{ID: devID, PK: info.PK, Name: info.Name, Channel: ch, Lan: info.Lan, Relay: info.Relay,
		Token: info.Token, PairCode: info.Code, PairedAt: 0.0, LastSeen: 0.0, Agent: map[string]any{},
		Jobs: newOrdered(), Pending: newOrdered(), Copied: map[string]string{}, Removing: map[string]bool{},
		waiter: make(chan error, 1)}
	e.putDevice(dev)
	e.startLink(dev)
	e.mu.Unlock()
	e.Poke()
	select {
	case err := <-dev.waiter:
		if err != nil {
			e.mu.Lock()
			e.forget(dev)
			e.mu.Unlock()
			return nil, err
		}
	case <-time.After(PairTimeout):
		e.mu.Lock()
		e.forget(dev)
		e.mu.Unlock()
		return nil, rerr(504, "the phone did not answer; is it on, and is the link still valid?")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.event("info", "Paired with "+orStr(dev.Name, dev.ID))
	return e.deviceState(dev), nil
}

// Unpair a device.
func (e *Engine) Unpair(devID string) error {
	e.mu.Lock()
	dev, ok := e.devices[devID]
	if !ok {
		e.mu.Unlock()
		return rerr(404, "no such device")
	}
	paired := dev.Paired
	if paired {
		e.send(dev, "pair.revoke", map[string]any{}, false, false)
	}
	e.mu.Unlock()
	if paired {
		time.Sleep(200 * time.Millisecond)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.forget(dev)
	e.event("info", "Unpaired "+orStr(dev.Name, dev.ID))
	return nil
}

func (e *Engine) forget(dev *Device) {
	if e.devices[dev.ID] == dev {
		e.popDevice(dev.ID)
	}
	if dev.Link != nil {
		dev.Link.Stop()
	}
	e.dropIdleHubs()
	_ = e.save()
	go e.Poke()
}

// ---- jobs

func (e *Engine) device(devID string) (*Device, error) {
	var paired []*Device
	for _, id := range e.devOrder {
		if d := e.devices[id]; d.Paired {
			paired = append(paired, d)
		}
	}
	if devID == "" && len(paired) == 1 {
		return paired[0], nil
	}
	for _, d := range paired {
		if d.ID == devID {
			return d, nil
		}
	}
	return nil, rerr(404, "no such paired device")
}

// AddRequest is a download for the phone.
type AddRequest struct {
	Device, URL, Page, Name, Folder, Kind string
	Headers                               map[string]any
	Start                                 bool
	Size                                  any
	Files                                 []string
}

// Add a download to a phone; returns its gid.
func (e *Engine) Add(r AddRequest) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, err := e.device(r.Device)
	if err != nil {
		return "", err
	}
	if features, ok := dev.Agent["features"].([]any); ok && r.Kind == "torrent" {
		has := false
		for _, f := range features {
			if f == "torrent" {
				has = true
			}
		}
		if !has {
			return "", rerr(409, "the app on %s is too old for torrents: install the new one", orStr(dev.Name, "the phone"))
		}
	}
	jobID := strings.ReplaceAll(UUID4(), "-", "")
	headers := r.Headers
	if headers == nil {
		headers = map[string]any{}
	}
	folder := r.Folder
	if folder == "" {
		folder = e.cfg.View().Remote.Folder
	}
	body := map[string]any{"job_id": jobID, "url": r.URL, "mirrors": []any{}, "headers": headers,
		"page": r.Page, "name": r.Name, "folder": folder, "size": r.Size, "sha256": nil, "start": r.Start,
		"queue": nil, "speed_limit": int64(0), "conns": e.cfg.View().Remote.Connections}
	if r.Kind != "" {
		body["kind"] = r.Kind
	}
	if len(r.Files) > 0 {
		files := make([]any, len(r.Files))
		for i, f := range r.Files {
			files[i] = f
		}
		body["files"] = files
	}
	pend := pyx.CopyShallow(body)
	pend["sentAt"] = now()
	dev.Pending.set(jobID, pend)
	e.send(dev, "job.add", body, false, false)
	go e.Poke()
	return Prefix + jobID, nil
}

func (e *Engine) locate(gid string) (*Device, string, error) {
	jobID := JobOf(gid)
	for _, id := range e.devOrder {
		d := e.devices[id]
		if _, ok := d.Jobs.get(jobID); ok {
			return d, jobID, nil
		}
		if _, ok := d.Pending.get(jobID); ok {
			return d, jobID, nil
		}
	}
	return nil, "", rerr(404, "unknown download")
}

func (e *Engine) cmd(gid, kind string, extra map[string]any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, jobID, err := e.locate(gid)
	if err != nil {
		return err
	}
	body := map[string]any{"job_ids": []any{jobID}}
	for k, v := range extra {
		body[k] = v
	}
	e.send(dev, kind, body, false, false)
	return nil
}

// Pause a phone download.
func (e *Engine) Pause(gid string) error { return e.cmd(gid, "cmd.pause", nil) }

// Resume a phone download.
func (e *Engine) Resume(gid string) error { return e.cmd(gid, "cmd.resume", nil) }

// Remove a phone download.
func (e *Engine) Remove(gid string, deleteFiles bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, jobID, err := e.locate(gid)
	if err != nil {
		return err
	}
	e.removeLocked(dev, jobID, deleteFiles)
	return nil
}

func (e *Engine) removeLocked(dev *Device, jobID string, deleteFiles bool) {
	job, _ := dev.Jobs.get(jobID)
	if deleteFiles || job["status"] != "done" {
		e.send(dev, "cmd.cancel", map[string]any{"job_ids": []any{jobID}, "delete_file": deleteFiles}, false, false)
	}
	e.send(dev, "cmd.remove", map[string]any{"job_ids": []any{jobID}}, false, false)
	dev.Removing[jobID] = true
	dev.Pending.pop(jobID)
	go e.Poke()
}

// Refresh gives a phone download a new URL.
func (e *Engine) Refresh(gid, u string, headers map[string]any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, jobID, err := e.locate(gid)
	if err != nil {
		return err
	}
	if headers == nil {
		headers = map[string]any{}
	}
	e.send(dev, "cmd.refresh", map[string]any{"job_id": jobID, "url": u, "headers": headers}, false, false)
	return nil
}

// Limit a download's (or the whole phone's) speed.
func (e *Engine) Limit(gid string, bytesPerS int64, devID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var dev *Device
	var jobID any
	var err error
	if gid != "" {
		var id string
		dev, id, err = e.locate(gid)
		jobID = id
	} else {
		dev, err = e.device(devID)
	}
	if err != nil {
		return err
	}
	e.send(dev, "cmd.limit", map[string]any{"job_id": jobID, "bytes_per_s": bytesPerS}, false, false)
	return nil
}

// ---- copy back (LAN only)

func (e *Engine) autoCopy(dev *Device) {
	if !e.AutoCopy() || dev.Link == nil || dev.Link.State() != LAN {
		return
	}
	for _, id := range append([]string{}, dev.Jobs.keys...) {
		job, _ := dev.Jobs.get(id)
		_, copied := dev.Copied[id]
		_, copying := e.copies[id]
		if job["status"] == "done" && job["added_by"] == e.Me.ID && !copied && !copying {
			e.startCopy(dev, id, true)
		}
	}
}

// Copy a finished phone download back here.
func (e *Engine) Copy(gid string) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, jobID, err := e.locate(gid)
	if err != nil {
		return nil, err
	}
	job, _ := dev.Jobs.get(jobID)
	if job["status"] != "done" {
		return nil, rerr(409, "it has not finished on the phone yet")
	}
	if dev.Link == nil || dev.Link.State() != LAN {
		return nil, rerr(409, "copying back works on the same network only")
	}
	if _, ok := e.copies[jobID]; !ok {
		e.startCopy(dev, jobID, false)
	}
	return map[string]any{"ok": true, "copying": true}, nil
}

// resumeCopies asks again for what was being copied when the phone went out of
// reach, from where each file had got to. stale: only those that got nothing
// for a while.
func (e *Engine) resumeCopies(dev *Device, stale bool) {
	for id, c := range e.copies {
		if _, ok := dev.Jobs.get(id); !ok || stale && now()-c.heard < copyStale {
			continue
		}
		c.heard = now()
		if !dev.Link.SendLan(e.fileGet(dev, c)) {
			e.dropCopy(id)
		}
	}
}

// copyStale: a copy that got nothing for this many seconds is asked for again.
const copyStale = 30

// PullEvery is how often remote.pull_missing looks.
var PullEvery = time.Minute

// pullRetry: a copy that failed (a full disk) is tried again after this many
// seconds, not at every look.
const pullRetry = 600

// watchMissing pulls what is missing here, in the background.
func (e *Engine) watchMissing(stop chan struct{}) {
	tick := time.NewTicker(PullEvery)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		if e.cfg.View().Remote.PullMissing {
			e.pullMissing()
		}
	}
}

// pullMissing checks every finished download this computer sent to a phone in
// reach and copies what is not on this computer: the whole download, or only
// the files missing from its folder.
func (e *Engine) pullMissing() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, id := range e.devOrder {
		dev := e.devices[id]
		if !dev.Paired || linkState(dev) != LAN {
			continue
		}
		e.resumeCopies(dev, true)
		for _, jobID := range append([]string{}, dev.Jobs.keys...) {
			job, _ := dev.Jobs.get(jobID)
			_, copying := e.copies[jobID]
			if copying || job["status"] != "done" || job["added_by"] != e.Me.ID || dev.Removing[jobID] ||
				now()-e.failed[jobID] < pullRetry {
				continue
			}
			plan, some := e.missing(dev, jobID, job)
			switch {
			case some && len(plan) == 0:
				continue
			case some:
				e.event("info", fmt.Sprintf("%s: %d file(s) missing here, copying from %s", jobName(jobID, job), len(plan), orStr(dev.Name, dev.ID)))
				// The rest was only looked at, not compared: the phone keeps its copy.
				e.beginCopy(dev, jobID, plan, true, true)
			default:
				e.startCopy(dev, jobID, false)
			}
		}
	}
	go e.Poke()
}

// missing looks for a finished phone download on this computer. some is false
// when nothing of it is here; else plan is what its folder lacks.
func (e *Engine) missing(dev *Device, jobID string, job map[string]any) (plan []planItem, some bool) {
	type want struct {
		path  string
		parts []string
		size  int64
	}
	var files []want
	for _, f := range jobFiles(job) {
		p := pyx.Str(f["path"])
		if parts := pathParts(p); safeParts(parts) {
			files = append(files, want{p, parts, intOf(f["size"])})
		}
	}
	single := len(files) == 0
	if single {
		name := jobName(jobID, job)
		files = []want{{name, []string{name}, intOf(orAny(job["total"], job["size"]))}}
	}
	foldered := true // all inside the one folder a torrent is
	for _, f := range files {
		foldered = foldered && len(f.parts) > 1 && f.parts[0] == files[0].parts[0]
	}
	// Where a copy went is known; a file of the same name elsewhere is it only
	// with the same size.
	type place struct {
		at    func(want) string
		known bool
	}
	var places []place
	if cp := dev.Copied[jobID]; cp != "" && exists(cp) {
		places = append(places, place{func(f want) string {
			switch {
			case foldered:
				return filepath.Join(append([]string{cp}, f.parts[1:]...)...)
			case len(files) == 1:
				return cp
			}
			return filepath.Join(append([]string{filepath.Dir(cp)}, f.parts...)...)
		}, true})
	}
	for _, folder := range []string{e.copyFolder(jobID, job), e.CopyDir()} {
		places = append(places, place{func(f want) string { return filepath.Join(append([]string{folder}, f.parts...)...) }, false})
	}
	for _, pl := range places {
		plan = nil
		found, differs := 0, false
		for _, f := range files {
			st, err := os.Stat(pl.at(f))
			switch {
			case err != nil:
				plan = append(plan, planItem{f.path, pl.at(f)})
			case pl.known || st.Mode().IsRegular() && st.Size() == f.size && f.size > 0:
				found++
			default:
				differs = true
			}
		}
		if pl.known || found > 0 && !differs {
			first := pl.at(files[0])
			if !single {
				first = torrentTop(first, files[0].path)
			}
			dev.Copied[jobID] = first
			e.dirty()
			return plan, true
		}
	}
	return nil, false
}

func jobName(jobID string, job map[string]any) string {
	nameSrc := jobID
	if pyx.Truthy(job["name"]) {
		nameSrc = pyx.Str(job["name"])
	}
	name := path.Base(nameSrc)
	if strings.HasSuffix(nameSrc, "/") || name == "." || name == ".." || name == "/" {
		return jobID
	}
	return name
}

// jobFiles are a torrent's files, as the phone lists them.
func jobFiles(job map[string]any) []map[string]any {
	var files []map[string]any
	for _, f := range pyx.L(job["files"]) {
		if fm, ok := f.(map[string]any); ok && pyx.Truthy(fm["path"]) {
			files = append(files, fm)
		}
	}
	return files
}

// copyFolder is where a download's copy goes: copy_dir when set, else where
// the same download would go on this computer (its biggest file decides).
func (e *Engine) copyFolder(jobID string, job map[string]any) string {
	if e.FolderFor == nil || e.cfg.View().Remote.CopyDir != "" {
		return e.CopyDir()
	}
	name, biggest := jobName(jobID, job), int64(-1)
	for _, f := range jobFiles(job) {
		if size := intOf(f["size"]); size > biggest {
			name, biggest = pyx.Str(f["path"]), size
		}
	}
	return filepath.Clean(expandUser(e.FolderFor(name)))
}

func (e *Engine) startCopy(dev *Device, jobID string, quiet bool) {
	job, _ := dev.Jobs.get(jobID)
	folder := e.copyFolder(jobID, job)
	name := jobName(jobID, job)
	plan, short := []planItem{{"", ""}}, false
	if files := jobFiles(job); len(files) > 0 {
		plan = torrentPlan(folder, files)
		if len(plan) == 0 {
			e.event("error", fmt.Sprintf("Copying %s from %s: nothing to copy", name, dev.Name))
			return
		}
		short = len(plan) < len(pyx.L(job["files"]))
	} else {
		plan[0].dest = freeName(filepath.Join(folder, name))
	}
	e.beginCopy(dev, jobID, plan, short, quiet)
}

// beginCopy asks for the plan's files one after another (a file "" is the
// whole of a download that is not a torrent).
func (e *Engine) beginCopy(dev *Device, jobID string, plan []planItem, short, quiet bool) {
	job, _ := dev.Jobs.get(jobID)
	name := jobName(jobID, job)
	c := &copyJob{jobID: jobID, final: plan[0].dest, part: plan[0].dest + ".part", rest: plan[1:], short: short,
		sha: sha256.New(), started: now(), heard: now()}
	if len(jobFiles(job)) > 0 {
		first := plan[0].file
		c.file = &first
	}
	err := os.MkdirAll(filepath.Dir(c.final), 0o755)
	if err == nil {
		c.fh, err = os.Create(c.part)
	}
	if err != nil {
		e.failed[jobID] = now()
		e.event("error", fmt.Sprintf("Copying %s from %s: %v", name, dev.Name, err))
		return
	}
	e.copies[jobID] = c
	if !quiet {
		e.event("info", fmt.Sprintf("Copying %s from %s", name, dev.Name))
	}
	if !dev.Link.SendLan(e.fileGet(dev, c)) {
		e.dropCopy(jobID)
	}
}

func (e *Engine) fileGet(dev *Device, c *copyJob) map[string]any {
	body := map[string]any{"job_id": c.jobID, "offset": c.offset}
	if c.file != nil {
		body["file"] = *c.file
	}
	return dev.Channel.Send("file.get", body, true, false)
}

func sameFile(c *copyJob, v any) bool {
	if c.file == nil {
		return v == nil
	}
	s, ok := v.(string)
	return ok && s == *c.file
}

func (e *Engine) onChunk(dev *Device, body map[string]any) {
	c := e.copies[pyx.Str(body["job_id"])]
	if c == nil || !sameFile(c, body["file"]) {
		return
	}
	c.heard = now()
	off := pyx.IntOr(orNil(body["offset"], int64(-1)), -1)
	if off != c.offset {
		dev.Link.SendLan(e.fileGet(dev, c))
		return
	}
	data, err := base64.StdEncoding.DecodeString(pyx.StrOr(body["data"], ""))
	if err != nil {
		return
	}
	if _, err := c.fh.Write(data); err != nil && c.err == nil {
		c.err = err
	}
	c.sha.Write(data)
	c.offset += int64(len(data))
}

func orNil(v, def any) any {
	if v == nil {
		return def
	}
	return v
}

func (e *Engine) onEnd(dev *Device, body map[string]any) {
	c := e.copies[pyx.Str(body["job_id"])]
	if c == nil || !sameFile(c, body["file"]) {
		return
	}
	size := pyx.IntOr(orNil(body["size"], int64(-1)), -1)
	ok := size == c.offset && (!pyx.Truthy(body["sha256"]) || body["sha256"] == hex.EncodeToString(c.sha.Sum(nil)))
	if err := c.fh.Close(); err != nil && c.err == nil {
		c.err = err
	}
	c.fh = nil
	if ok && c.err == nil {
		c.err = os.Rename(c.part, c.final)
	}
	ok = ok && c.err == nil
	c.unsure = c.unsure || !pyx.Truthy(body["sha256"])
	if ok && len(c.rest) > 0 {
		c.done++
		next := c.rest[0]
		c.rest = c.rest[1:]
		f := next.file
		c.file, c.final = &f, next.dest
		c.part = c.final + ".part"
		_ = os.MkdirAll(filepath.Dir(c.final), 0o755)
		c.offset = 0
		c.sha = sha256.New()
		fh, err := os.Create(c.part)
		if err != nil {
			e.dropCopy(c.jobID)
			return
		}
		c.fh = fh
		if !dev.Link.SendLan(e.fileGet(dev, c)) {
			e.dropCopy(c.jobID)
		}
		return
	}
	delete(e.copies, c.jobID)
	if ok {
		if c.file != nil {
			top := torrentTop(c.final, *c.file)
			dev.Copied[c.jobID] = top
			e.event("info", fmt.Sprintf("Copied %s (%d files) from %s to %s", filepath.Base(top), c.done+1, dev.Name, filepath.Dir(top)))
		} else {
			dev.Copied[c.jobID] = c.final
			e.event("info", fmt.Sprintf("Copied %s from %s to %s", filepath.Base(c.final), dev.Name, filepath.Dir(c.final)))
		}
	} else {
		_ = os.Remove(c.part)
		e.failed[c.jobID] = now()
		why := "the file did not match"
		if c.err != nil {
			why = c.err.Error()
		}
		e.event("error", fmt.Sprintf("Copying %s from %s failed: %s", filepath.Base(c.final), dev.Name, why))
	}
	// "ok" lets a phone set to delete copied files do so: only for a whole copy.
	whole := ok && !c.short && !c.unsure
	e.send(dev, "file.done", map[string]any{"job_id": c.jobID, "ok": whole}, false, false)
	if whole {
		e.copied(dev, c.jobID)
	}
}

// copied: a download is here whole. Deletes the phone's copy when Settings
// says so, and tells OnCopied (the "copied from the phone" actions).
func (e *Engine) copied(dev *Device, jobID string) {
	job, ok := dev.Jobs.get(jobID)
	if !ok {
		return
	}
	row := e.row(dev, jobID, job, linkState(dev))
	if e.cfg.View().Remote.DeleteAfterCopy && e.deleteCopied(dev, jobID) {
		e.event("info", fmt.Sprintf("Deleted %s from %s: it is copied here", row.Name, orStr(dev.Name, dev.ID)))
	}
	if e.OnCopied != nil {
		go e.OnCopied(row)
	}
}

// deleteCopied deletes a copied download and its files on the phone; false
// when it is gone already.
func (e *Engine) deleteCopied(dev *Device, jobID string) bool {
	if _, ok := dev.Jobs.get(jobID); !ok || dev.Removing[jobID] {
		return false
	}
	e.removeLocked(dev, jobID, true)
	return true
}

// DeleteCopied deletes a download from the phone, files and all, once it is
// copied here; says what it did.
func (e *Engine) DeleteCopied(gid string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, jobID, err := e.locate(gid)
	if err != nil {
		return "already gone", nil
	}
	if dev.Copied[jobID] == "" {
		return "", rerr(409, "it is not copied here yet")
	}
	if !e.deleteCopied(dev, jobID) {
		return "already gone", nil
	}
	return "", nil
}

func (e *Engine) dropCopy(jobID string) {
	c, ok := e.copies[jobID]
	if !ok {
		return
	}
	delete(e.copies, jobID)
	if c.fh != nil {
		c.fh.Close()
	}
	_ = os.Remove(c.part)
}

// ---- what the UIs see

func linkState(dev *Device) string {
	if dev.Link == nil {
		return OFFLINE
	}
	return dev.Link.State()
}

// Rows are the phone downloads as download rows.
func (e *Engine) Rows() []*state.Row {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []*state.Row{}
	for _, id := range e.devOrder {
		dev := e.devices[id]
		if !dev.Paired {
			continue
		}
		link := linkState(dev)
		for _, jobID := range dev.Pending.keys {
			body := pyx.CopyShallow(dev.Pending.m[jobID])
			body["status"] = "pending"
			out = append(out, e.row(dev, jobID, body, link))
		}
		for _, jobID := range dev.Jobs.keys {
			job := dev.Jobs.m[jobID]
			if dev.Removing[jobID] || job["status"] == "cancelled" {
				continue
			}
			out = append(out, e.row(dev, jobID, job, link))
		}
	}
	return out
}

func intOf(v any) int64 { n, _ := pyx.Int(v); return n }

func (e *Engine) row(dev *Device, jobID string, job map[string]any, link string) *state.Row {
	status := job["status"]
	total := intOf(orAny(orAny(job["total"], job["size"]), int64(0)))
	done := intOf(orAny(job["done"], int64(0)))
	speed := int64(0)
	// A phone out of reach sends no progress: its last speed is not current.
	if status == "active" && (link == LAN || link == RELAY) {
		speed = intOf(orAny(job["speed"], int64(0)))
	}
	errm, _ := orAny(job["error"], map[string]any{}).(map[string]any)
	copied := dev.Copied[jobID]
	stage := "accepted"
	if status == "pending" {
		stage = "queued"
		if link == LAN || link == RELAY {
			stage = "sent"
		}
	}
	rowStatus := "waiting"
	if status != "pending" {
		if s, ok := Status[pyx.StrOr(status, "")]; ok {
			rowStatus = s
		}
	}
	name := ""
	if pyx.Truthy(job["name"]) {
		name = pyx.Str(job["name"])
	} else {
		u := pyx.Str(orNil(job["url"], ""))
		u = strings.SplitN(u, "?", 2)[0]
		name = u[strings.LastIndex(u, "/")+1:]
	}
	if name == "" {
		name = jobID
	}
	var progress float64
	switch {
	case total != 0:
		progress = pyx.Round(float64(done)/float64(total)*100, 2)
	case status == "done":
		progress = 100
	}
	dir := ""
	if copied != "" {
		dir = filepath.Dir(copied)
	}
	var eta *int64
	if v, ok := pyx.Int(job["eta"]); ok && speed != 0 {
		eta = &v
	}
	numFiles := int64(len(pyx.L(job["files"])))
	if numFiles == 0 {
		numFiles = 1
	}
	var errCode, errMsg *string
	if status == "error" {
		errCode, errMsg = strPtr(errm["code"]), strPtr(errm["message"])
	}
	addedBy, has := job["added_by"]
	if !has {
		if status == "pending" {
			addedBy = e.Me.ID
		} else {
			addedBy = ""
		}
	}
	mineV, has := job["added_by"]
	if !has {
		mineV = e.Me.ID
	}
	_, copying := e.copies[jobID]
	return &state.Row{
		GID: Prefix + jobID, Engine: EngineName, Status: rowStatus, Name: name,
		Total: total, Completed: done, Progress: progress,
		DownloadSpeed: speed, Connections: intOf(orAny(job["conns"], int64(0))),
		Dir: dir, ETA: eta, NumFiles: int(numFiles),
		ErrorCode: errCode, ErrorMessage: errMsg, FollowedBy: []string{},
		Path: copied, FirstURI: pyx.StrOr(job["url"], ""),
		Device: &state.RemoteDevice{ID: dev.ID, Name: orStr(dev.Name, dev.ID), Link: link},
		Job: &state.RemoteJob{Stage: stage, Folder: pyx.StrOr(job["folder"], ""), Path: pyx.StrOr(job["path"], ""),
			Kind: pyx.StrOr(orAny(job["kind"], ""), ""), AddedBy: pyx.StrOr(addedBy, ""), Mine: pyEq(mineV, e.Me.ID),
			Copied: copied != "", Copying: copying, CanCopy: status == "done" && link == LAN},
	}
}

func strPtr(v any) *string {
	if v == nil {
		return nil
	}
	s := pyx.Str(v)
	return &s
}

// Detail of one phone download, shaped like aria2's.
func (e *Engine) Detail(gid string) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, jobID, err := e.locate(gid)
	if err != nil {
		return nil, err
	}
	job, ok := dev.Jobs.get(jobID)
	if !ok || len(job) == 0 {
		p, _ := dev.Pending.get(jobID)
		job = pyx.CopyShallow(p)
		job["status"] = "pending"
	}
	row := e.row(dev, jobID, job, linkState(dev))
	uris := []any{}
	if row.FirstURI != "" {
		uris = append(uris, map[string]any{"uri": row.FirstURI, "status": "used"})
	}
	rj := row.Job
	rem := map[string]any{"stage": rj.Stage, "folder": rj.Folder, "path": rj.Path, "kind": rj.Kind,
		"addedBy": rj.AddedBy, "mine": rj.Mine, "copied": rj.Copied, "copying": rj.Copying, "canCopy": rj.CanCopy,
		"device": row.Device, "job": job}
	return map[string]any{
		"status": map[string]any{"gid": gid, "status": row.Status, "totalLength": pyx.Str(row.Total),
			"completedLength": pyx.Str(row.Completed), "dir": row.Dir},
		"files": []any{}, "uris": uris, "options": map[string]any{}, "servers": []any{}, "peers": []any{},
		"pieceMap": "", "remote": rem,
	}, nil
}

func (e *Engine) deviceState(dev *Device) map[string]any {
	link := linkState(dev)
	errS := dev.Err
	if errS == "" && dev.Link != nil && link == OFFLINE {
		errS = dev.Link.LastError()
	}
	return map[string]any{"id": dev.ID, "name": orStr(dev.Name, dev.ID), "paired": dev.Paired, "link": link,
		"online": link == LAN || link == RELAY, "lan": dev.Lan, "relay": dev.Relay, "lastSeen": dev.LastSeen,
		"pairedAt": dev.PairedAt, "agent": pyx.CopyShallow(dev.Agent), "jobs": int64(len(dev.Jobs.keys) + len(dev.Pending.keys)),
		"error": errS}
}

// PublicState for the snapshot.
func (e *Engine) PublicState() map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := ""
	if e.Me != nil {
		id = e.Me.ID
	}
	devs := []any{}
	for _, k := range e.devOrder {
		devs = append(devs, e.deviceState(e.devices[k]))
	}
	return map[string]any{"enabled": e.Enabled() && e.started, "id": id, "autoCopy": e.AutoCopy(), "devices": devs,
		"relays": int64(len(e.hubs))}
}

// pySplitExt is Path.stem / Path.suffix.
func pySplitExt(name string) (string, string) {
	i := strings.LastIndexByte(name, '.')
	if i > 0 && i < len(name)-1 {
		return name[:i], name[i:]
	}
	return name, ""
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func freeName(p string) string {
	if !exists(p) && !exists(p+".part") {
		return p
	}
	dir, name := filepath.Split(p)
	stem, suffix := pySplitExt(name)
	for n := 1; n < 1000; n++ {
		c := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, suffix))
		if !exists(c) && !exists(c+".part") {
			return c
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s (%s)%s", stem, strings.ReplaceAll(UUID4(), "-", "")[:6], suffix))
}

func freeDir(p string) string {
	if !exists(p) {
		return p
	}
	for n := 1; n < 1000; n++ {
		c := fmt.Sprintf("%s (%d)", p, n)
		if !exists(c) {
			return c
		}
	}
	return fmt.Sprintf("%s (%s)", p, strings.ReplaceAll(UUID4(), "-", "")[:6])
}

func pathParts(p string) []string {
	var parts []string
	for _, s := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return parts
}

// safeParts: a path that stays inside the folder it is put in.
func safeParts(parts []string) bool {
	for _, s := range parts {
		if s == "." || s == ".." {
			return false
		}
	}
	return len(parts) > 0
}

func torrentPlan(folder string, files []map[string]any) []planItem {
	var plan []planItem
	tops := map[string]string{}
	for _, f := range files {
		p := pyx.Str(f["path"])
		parts := pathParts(p)
		if !safeParts(parts) {
			continue
		}
		if len(parts) == 1 {
			plan = append(plan, planItem{p, freeName(filepath.Join(folder, parts[0]))})
			continue
		}
		top, ok := tops[parts[0]]
		if !ok {
			top = freeDir(filepath.Join(folder, parts[0]))
			tops[parts[0]] = top
		}
		plan = append(plan, planItem{p, filepath.Join(append([]string{top}, parts[1:]...)...)})
	}
	return plan
}

func torrentTop(final, file string) string {
	depth := len(pathParts(file))
	if depth <= 1 {
		return final
	}
	top := final
	for i := 0; i < depth-1; i++ {
		top = filepath.Dir(top)
	}
	return top
}

// PairedIDs are the paired phones' ids, in pairing order.
func (e *Engine) PairedIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, id := range e.devOrder {
		if e.devices[id].Paired {
			out = append(out, id)
		}
	}
	return out
}
