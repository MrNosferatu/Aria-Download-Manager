// Package fakearia2 is a small fake aria2 JSON-RPC server, for testing the
// manager without aria2c.
//
// It simulates HTTP downloads, one of which deliberately stalls after a few
// seconds so the stall-recovery rule can be seen end to end; a pause/unpause
// cycle "fixes" the stall, like a real flaky server.
package fakearia2

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Speeds.
const (
	NormalSpeed = 2 * 1024 * 1024 // 2 MiB/s
	StallSpeed  = 8 * 1024        // 8 KiB/s, well under a 50 KiB/s rule
)

// Download is one fake download. Read and change it under Fake.Lock.
type Download struct {
	GID          string
	Name         string
	Total        int64
	Completed    int64
	Status       string
	Dir          string
	Options      map[string]any
	URIs         []string
	Created      float64
	StallAfter   float64 // < 0: never stalls
	StalledSince float64
	PauseCount   int
	ResumeCount  int
	ErrorCode    string
	ErrorMessage string
	// A multi-file torrent: per-file sizes and bytes done, downloaded in
	// index order among the selected ones.
	FileSizes []int64
	FileDone  []int64
	Torrent   bool
	Seeding   bool
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func newDownload(gid, name string, total int64, stallAfter float64) *Download {
	return &Download{GID: gid, Name: name, Total: total, Status: "active", Dir: "/tmp/fake-downloads",
		Options: map[string]any{"split": "16", "max-connection-per-server": "16"},
		URIs:    []string{"https://example.invalid/" + name}, Created: now(), StallAfter: stallAfter,
		ErrorCode: "0"}
}

// Selected are the 0-based indices of the selected files.
func (d *Download) Selected() []int {
	raw := ""
	if v, ok := d.Options["select-file"]; ok && v != nil {
		raw = fmt.Sprint(v)
	}
	if raw == "" {
		out := make([]int, len(d.FileSizes))
		for i := range out {
			out[i] = i
		}
		return out
	}
	var out []int
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			if n, err := strconv.Atoi(p); err == nil {
				out = append(out, n-1)
			}
		}
	}
	sort.Ints(out)
	return out
}

func (d *Download) selectionDone() bool {
	for _, i := range d.Selected() {
		if i >= 0 && i < len(d.FileSizes) && d.FileDone[i] < d.FileSizes[i] {
			return false
		}
	}
	return true
}

func (d *Download) settle() {
	if !d.selectionDone() {
		d.Seeding = false
		return
	}
	if fmt.Sprint(d.Options["seed-time"]) == "0" {
		d.Seeding = false
		d.Status = "complete"
	} else {
		d.Seeding = true
	}
}

// Speed now.
func (d *Download) Speed() int64 {
	if d.Status != "active" || d.Seeding {
		return 0
	}
	limit, _ := strconv.ParseInt(fmt.Sprint(d.Options["max-download-limit"]), 10, 64)
	if d.StallAfter < 0 {
		if limit > 0 && limit < NormalSpeed {
			return limit
		}
		return NormalSpeed
	}
	since := d.StalledSince
	if since == 0 {
		since = d.Created
	}
	if now()-since >= d.StallAfter {
		return StallSpeed
	}
	return NormalSpeed
}

func (d *Download) tick(dt float64) {
	if d.Status != "active" {
		return
	}
	if d.FileSizes != nil {
		budget := int64(float64(d.Speed()) * dt)
		for _, i := range d.Selected() {
			if i < 0 || i >= len(d.FileSizes) {
				continue
			}
			take := min(budget, d.FileSizes[i]-d.FileDone[i])
			d.FileDone[i] += take
			budget -= take
		}
		var sum int64
		for _, n := range d.FileDone {
			sum += n
		}
		d.Completed = sum
		d.settle()
		return
	}
	d.Completed = min(d.Total, d.Completed+int64(float64(d.Speed())*dt))
	if d.Completed >= d.Total {
		d.Status = "complete"
	}
}

func (d *Download) pause() {
	switch d.Status {
	case "active":
		d.PauseCount++
		d.Status = "paused"
	case "waiting":
		d.Status = "paused"
	}
}

func (d *Download) unpause() {
	if d.Status == "paused" {
		d.ResumeCount++
		d.Status = "waiting" // the scheduler decides, as in real aria2
		d.StalledSince = now()
	}
}

func s(n int64) string { return strconv.FormatInt(n, 10) }

// Dict is the download in aria2's wire format (keys: only those).
func (d *Download) Dict(keys []string) map[string]any {
	pieces := max(1, d.Total/(1024*1024))
	var done int64
	if d.Total > 0 {
		done = int64(float64(pieces) * (float64(d.Completed) / float64(d.Total)))
	}
	bits := strings.Repeat("1", int(done)) + strings.Repeat("0", int(pieces-done))
	var bf strings.Builder
	for i := 0; i < len(bits); i += 4 {
		chunk := bits[i:min(i+4, len(bits))]
		chunk += strings.Repeat("0", 4-len(chunk))
		n, _ := strconv.ParseInt(chunk, 2, 64)
		fmt.Fprintf(&bf, "%x", n)
	}
	uris := []any{}
	for _, u := range d.URIs {
		uris = append(uris, map[string]any{"uri": u, "status": "used"})
	}
	seeder, conns := "false", "0"
	if d.Seeding {
		seeder = "true"
	}
	if d.Status == "active" {
		conns = "8"
	}
	data := map[string]any{
		"gid": d.GID, "status": d.Status, "totalLength": s(d.Total), "completedLength": s(d.Completed),
		"uploadLength": "0", "downloadSpeed": s(d.Speed()), "uploadSpeed": "0", "connections": conns,
		"numSeeders": "0", "seeder": seeder, "dir": d.Dir, "numPieces": s(pieces),
		"pieceLength": s(1024 * 1024), "bitfield": bf.String(), "errorCode": d.ErrorCode,
		"errorMessage": d.ErrorMessage,
		"files": []any{map[string]any{"index": "1", "path": filepath.Join(d.Dir, d.Name), "length": s(d.Total),
			"completedLength": s(d.Completed), "selected": "true", "uris": uris}},
	}
	if d.FileSizes != nil {
		chosen := map[int]bool{}
		for _, i := range d.Selected() {
			chosen[i] = true
		}
		var total, completed int64
		files := []any{}
		for i, size := range d.FileSizes {
			sel := "false"
			if chosen[i] {
				sel = "true"
				total += size
				completed += d.FileDone[i]
			}
			files = append(files, map[string]any{"index": strconv.Itoa(i + 1),
				"path": filepath.Join(d.Dir, d.Name, fmt.Sprintf("file%d.bin", i+1)), "length": s(size),
				"completedLength": s(d.FileDone[i]), "selected": sel, "uris": []any{}})
		}
		data["totalLength"], data["completedLength"], data["files"] = s(total), s(completed), files
	}
	if d.Torrent {
		data["bittorrent"] = map[string]any{"info": map[string]any{"name": d.Name}}
		data["infoHash"] = strings.Repeat("0", 40)
	}
	if len(keys) == 0 {
		return data
	}
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := data[k]; ok {
			out[k] = v
		}
	}
	return out
}

// Fake is the server's state. Hold Lock while reading or changing it.
type Fake struct {
	sync.Mutex
	Secret        string
	Downloads     map[string]*Download
	GlobalOptions map[string]any
	Queue         []string
	counter       int
	// OnShutdown runs after aria2.shutdown is answered.
	OnShutdown func()

	stop chan struct{}
	srv  *http.Server
	// Port it listens on.
	Port int
}

// New fake, ticking.
func New(secret string) *Fake {
	f := &Fake{Secret: secret, Downloads: map[string]*Download{}, stop: make(chan struct{}),
		GlobalOptions: map[string]any{"dir": "/tmp/fake-downloads", "max-concurrent-downloads": "5",
			"max-connection-per-server": "16", "split": "16", "min-split-size": "1M",
			"max-overall-download-limit": "0", "max-overall-upload-limit": "0", "continue": "true",
			"file-allocation": "prealloc"}}
	go f.ticker()
	return f
}

func (f *Fake) ticker() {
	last := now()
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-f.stop:
			return
		case <-t.C:
		}
		n := now()
		dt := n - last
		last = n
		f.Lock()
		for _, d := range f.Downloads {
			d.tick(dt)
		}
		f.schedule()
		f.Unlock()
	}
}

// schedule promotes waiting downloads while below max-concurrent-downloads.
func (f *Fake) schedule() {
	limit, err := strconv.Atoi(fmt.Sprint(f.GlobalOptions["max-concurrent-downloads"]))
	if err != nil {
		limit = 5
	}
	limit = max(1, limit)
	active := 0
	for _, d := range f.Downloads {
		if d.Status == "active" {
			active++
		}
	}
	for _, gid := range f.Queue {
		if active >= limit {
			return
		}
		if d := f.Downloads[gid]; d != nil && d.Status == "waiting" {
			d.Status = "active"
			d.StalledSince = now()
			active++
		}
	}
}

func (f *Fake) newGID() string {
	f.counter++
	return fmt.Sprintf("%016x", f.counter)
}

// Add a download (lock held by the caller, or not yet serving).
func (f *Fake) Add(name string, total int64, stallAfter float64, status string) *Download {
	d := newDownload(f.newGID(), name, total, stallAfter)
	d.Status = status
	f.Downloads[d.GID] = d
	f.Queue = append(f.Queue, d.GID)
	return d
}

// AddLocked is Add under the lock.
func (f *Fake) AddLocked(name string, total int64, stallAfter float64, status string) *Download {
	f.Lock()
	defer f.Unlock()
	return f.Add(name, total, stallAfter, status)
}

// Seed the three usual downloads: big.iso (stalls after 4 s), movie.mkv, queued.zip.
func (f *Fake) Seed(queued bool) {
	f.Lock()
	defer f.Unlock()
	f.Add("big.iso", 4*1024*1024*1024, 4.0, "active")
	f.Add("movie.mkv", 2*1024*1024*1024, -1, "active")
	if queued {
		f.Add("queued.zip", 100*1024*1024, -1, "waiting")
	}
}

// With runs fn under the lock.
func (f *Fake) With(fn func()) { f.Lock(); defer f.Unlock(); fn() }

// ByName finds a download by name (lock held).
func (f *Fake) ByName(name string) *Download {
	for _, d := range f.Downloads {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// Status of a download, "" when there is none.
func (f *Fake) Status(gid string) string {
	f.Lock()
	defer f.Unlock()
	if d := f.Downloads[gid]; d != nil {
		return d.Status
	}
	return ""
}

// Option of a download, "" when unset.
func (f *Fake) Option(gid, key string) (string, bool) {
	f.Lock()
	defer f.Unlock()
	if d := f.Downloads[gid]; d != nil {
		if v, ok := d.Options[key]; ok {
			return fmt.Sprint(v), true
		}
	}
	return "", false
}

// OptionsOf a download, copied.
func (f *Fake) OptionsOf(gid string) map[string]any {
	f.Lock()
	defer f.Unlock()
	out := map[string]any{}
	if d := f.Downloads[gid]; d != nil {
		for k, v := range d.Options {
			out[k] = v
		}
	}
	return out
}

// Global option.
func (f *Fake) Global(key string) string {
	f.Lock()
	defer f.Unlock()
	return fmt.Sprint(f.GlobalOptions[key])
}

// SetGlobal option.
func (f *Fake) SetGlobal(key, value string) { f.Lock(); f.GlobalOptions[key] = value; f.Unlock() }

var errUnauthorized = errors.New("Unauthorized")

func (f *Fake) get(gid any) (*Download, error) {
	d := f.Downloads[fmt.Sprint(gid)]
	if d == nil {
		return nil, fmt.Errorf("No such download: %v", gid)
	}
	return d, nil
}

func keysOf(v any) []string {
	l, _ := v.([]any)
	var out []string
	for _, k := range l {
		out = append(out, fmt.Sprint(k))
	}
	return out
}

func param(params []any, i int) any {
	if i < len(params) {
		return params[i]
	}
	return nil
}

func dict(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

// Dispatch one call (lock held).
func (f *Fake) Dispatch(method string, params []any) (any, error) {
	if f.Secret != "" {
		if len(params) == 0 || params[0] != "token:"+f.Secret {
			return nil, errUnauthorized
		}
		params = params[1:]
	}
	switch method {
	case "aria2.getVersion":
		return map[string]any{"version": "1.37.0-fake", "enabledFeatures": []any{"BitTorrent"}}, nil
	case "aria2.tellActive":
		keys := keysOf(param(params, 0))
		out := []any{}
		for _, gid := range f.order() {
			if d := f.Downloads[gid]; d.Status == "active" {
				out = append(out, d.Dict(keys))
			}
		}
		return out, nil
	case "aria2.tellWaiting", "aria2.tellStopped":
		keys := keysOf(param(params, 2))
		waiting := strings.HasSuffix(method, "Waiting")
		var items []*Download
		for _, gid := range f.order() {
			d := f.Downloads[gid]
			if waiting && (d.Status == "waiting" || d.Status == "paused") ||
				!waiting && (d.Status == "complete" || d.Status == "error" || d.Status == "removed") {
				items = append(items, d)
			}
		}
		if waiting {
			pos := map[string]int{}
			for i, g := range f.Queue {
				pos[g] = i
			}
			at := func(g string) int {
				if p, ok := pos[g]; ok {
					return p
				}
				return 999
			}
			sort.SliceStable(items, func(i, j int) bool { return at(items[i].GID) < at(items[j].GID) })
		}
		out := []any{}
		for _, d := range items {
			out = append(out, d.Dict(keys))
		}
		return out, nil
	case "aria2.getGlobalStat":
		var speed int64
		var active, waiting, stopped int
		for _, d := range f.Downloads {
			switch d.Status {
			case "active":
				active++
				speed += d.Speed()
			case "waiting", "paused":
				waiting++
			case "complete", "error":
				stopped++
			}
		}
		return map[string]any{"downloadSpeed": s(speed), "uploadSpeed": "0", "numActive": strconv.Itoa(active),
			"numWaiting": strconv.Itoa(waiting), "numStopped": strconv.Itoa(stopped),
			"numStoppedTotal": strconv.Itoa(len(f.Downloads))}, nil
	case "aria2.addUri":
		uris := keysOf(param(params, 0))
		options := dict(param(params, 1))
		name := ""
		if v, ok := options["out"]; ok && fmt.Sprint(v) != "" {
			name = fmt.Sprint(v)
		} else if len(uris) > 0 {
			parts := strings.Split(strings.TrimRight(uris[0], "/"), "/")
			name = parts[len(parts)-1]
		}
		if name == "" {
			name = "download"
		}
		status := "active"
		if options["pause"] == "true" {
			status = "paused"
		}
		// Small on purpose: added downloads finish in ~2 s.
		d := f.Add(name, 4*1024*1024, -1, status)
		d.URIs = uris
		for k, v := range options {
			d.Options[k] = v
		}
		if v, ok := options["dir"]; ok && fmt.Sprint(v) != "" {
			d.Dir = fmt.Sprint(v)
		}
		return d.GID, nil
	case "aria2.addTorrent":
		// A test can describe the torrent as base64 JSON: {"name", "files"}.
		var spec struct {
			Name  string  `json:"name"`
			Files []int64 `json:"files"`
		}
		raw, err := base64.StdEncoding.DecodeString(fmt.Sprint(param(params, 0)))
		ok := err == nil && json.Unmarshal(raw, &spec) == nil && len(spec.Files) > 0
		options := dict(param(params, 2))
		var d *Download
		if ok {
			name := spec.Name
			if name == "" {
				name = "pack"
			}
			var total int64
			for _, n := range spec.Files {
				total += n
			}
			status := "active"
			if options["pause"] == "true" {
				status = "paused"
			}
			d = f.Add(name, total, -1, status)
			d.FileSizes = append([]int64{}, spec.Files...)
			d.FileDone = make([]int64, len(spec.Files))
		} else {
			d = f.Add("fake.torrent.payload", 700*1024*1024, -1, "active")
		}
		d.Torrent = true
		for k, v := range options {
			d.Options[k] = v
		}
		return d.GID, nil
	case "aria2.tellStatus":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		return d.Dict(keysOf(param(params, 1))), nil
	case "aria2.pause", "aria2.forcePause":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		wasActive := d.Status == "active"
		d.pause()
		if wasActive { // "placed in the front of the waiting queue"
			f.dequeue(d.GID)
			f.Queue = append([]string{d.GID}, f.Queue...)
		}
		return d.GID, nil
	case "aria2.unpause":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		d.unpause()
		return d.GID, nil
	case "aria2.remove", "aria2.forceRemove":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		d.Status = "removed"
		return d.GID, nil
	case "aria2.removeDownloadResult":
		gid := fmt.Sprint(param(params, 0))
		if f.Downloads[gid] == nil {
			return nil, fmt.Errorf("'%s'", gid)
		}
		delete(f.Downloads, gid)
		return "OK", nil
	case "aria2.changeOption":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		for k, v := range dict(param(params, 1)) {
			d.Options[k] = v
		}
		if d.FileSizes != nil && d.Status == "active" {
			d.settle()
		}
		return "OK", nil
	case "aria2.getOption":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		out := map[string]any{}
		for k, v := range d.Options {
			out[k] = v
		}
		return out, nil
	case "aria2.getGlobalOption":
		out := map[string]any{}
		for k, v := range f.GlobalOptions {
			out[k] = v
		}
		return out, nil
	case "aria2.changeGlobalOption":
		for k, v := range dict(param(params, 0)) {
			f.GlobalOptions[k] = fmt.Sprint(v)
		}
		return "OK", nil
	case "aria2.getUris":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, u := range d.URIs {
			out = append(out, map[string]any{"uri": u, "status": "used"})
		}
		return out, nil
	case "aria2.getFiles":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		return d.Dict(nil)["files"], nil
	case "aria2.getServers":
		d, err := f.get(param(params, 0))
		if err != nil {
			return nil, err
		}
		if d.Status != "active" {
			return []any{}, nil
		}
		srv := map[string]any{"uri": d.URIs[0], "currentUri": d.URIs[0], "downloadSpeed": s(d.Speed() / 2)}
		return []any{map[string]any{"index": "1", "servers": []any{srv, srv}}}, nil
	case "aria2.getPeers":
		return []any{}, nil
	case "aria2.changePosition":
		gid := fmt.Sprint(param(params, 0))
		pos, _ := strconv.Atoi(fmt.Sprint(param(params, 1)))
		how := fmt.Sprint(param(params, 2))
		cur := -1
		for i, g := range f.Queue {
			if g == gid {
				cur = i
			}
		}
		if cur < 0 {
			return int64(0), nil
		}
		target := map[string]int{"POS_SET": pos, "POS_CUR": cur + pos, "POS_END": len(f.Queue) + pos}[how]
		target = max(0, min(len(f.Queue)-1, target))
		f.dequeue(gid)
		f.Queue = append(f.Queue[:target], append([]string{gid}, f.Queue[target:]...)...)
		return int64(target), nil
	case "aria2.pauseAll", "aria2.forcePauseAll":
		for _, d := range f.Downloads {
			d.pause()
		}
		return "OK", nil
	case "aria2.unpauseAll":
		for _, d := range f.Downloads {
			d.unpause()
		}
		return "OK", nil
	case "aria2.purgeDownloadResult":
		for gid, d := range f.Downloads {
			if d.Status == "complete" || d.Status == "error" || d.Status == "removed" {
				delete(f.Downloads, gid)
			}
		}
		return "OK", nil
	case "aria2.saveSession", "aria2.shutdown", "aria2.forceShutdown":
		if method != "aria2.saveSession" && f.OnShutdown != nil {
			go func() { time.Sleep(200 * time.Millisecond); f.OnShutdown() }()
		}
		return "OK", nil
	}
	return nil, fmt.Errorf("%s", method)
}

// order: downloads in the order they were added.
func (f *Fake) order() []string {
	gids := make([]string, 0, len(f.Downloads))
	for g := range f.Downloads {
		gids = append(gids, g)
	}
	sort.Strings(gids)
	return gids
}

func (f *Fake) dequeue(gid string) {
	for i, g := range f.Queue {
		if g == gid {
			f.Queue = append(f.Queue[:i:i], f.Queue[i+1:]...)
			return
		}
	}
}

// ServeHTTP is the JSON-RPC endpoint.
func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	send := func(body any, status int) {
		raw, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}
	var payload struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
		Params []any  `json:"params"`
	}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil {
		send(map[string]any{"error": map[string]any{"code": -32700, "message": "parse error"}}, 400)
		return
	}
	payload.Params = plain(payload.Params).([]any)
	f.Lock()
	var result any
	var err error
	if payload.Method == "system.multicall" {
		results := []any{}
		calls, _ := param(payload.Params, 0).([]any)
		for _, c := range calls {
			call := dict(c)
			ps, _ := call["params"].([]any)
			v, e := f.Dispatch(fmt.Sprint(call["methodName"]), ps)
			if e != nil {
				results = append(results, map[string]any{"faultCode": 1, "faultString": e.Error()})
			} else {
				results = append(results, []any{v})
			}
		}
		result = results
	} else {
		result, err = f.Dispatch(payload.Method, payload.Params)
	}
	f.Unlock()
	if err != nil {
		// Real aria2 answers application errors with HTTP 400 and a JSON-RPC error.
		send(map[string]any{"jsonrpc": "2.0", "id": payload.ID, "error": map[string]any{"code": 1, "message": err.Error()}}, 400)
		return
	}
	send(map[string]any{"jsonrpc": "2.0", "id": payload.ID, "result": result}, 200)
}

func plain(v any) any {
	switch x := v.(type) {
	case []any:
		for i := range x {
			x[i] = plain(x[i])
		}
		if x == nil {
			return []any{}
		}
		return x
	case map[string]any:
		for k := range x {
			x[k] = plain(x[k])
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		fl, _ := x.Float64()
		return fl
	}
	if v == nil {
		return []any{}
	}
	return v
}

// Listen serves on 127.0.0.1:port (0: any free port).
func (f *Fake) Listen(port int) error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	f.Port = ln.Addr().(*net.TCPAddr).Port
	f.srv = &http.Server{Handler: f}
	go func() { _ = f.srv.Serve(ln) }()
	return nil
}

// Close stops serving and ticking.
func (f *Fake) Close() {
	select {
	case <-f.stop:
	default:
		close(f.stop)
	}
	if f.srv != nil {
		_ = f.srv.Close()
	}
}

// Serve is the usual setup: a seeded fake on a free port.
func Serve(secret string, seed bool) (*Fake, error) {
	f := New(secret)
	if seed {
		f.Seed(true)
	}
	if err := f.Listen(0); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// EnvAria2c, set to "1", makes a binary that calls MaybeRunAria2c act as aria2c.
const EnvAria2c = "ADM_FAKE_ARIA2C"

// ShimName: a binary started under this name (a symlink) acts as aria2c too.
const ShimName = "fake_aria2c"

// MaybeRunAria2c: when EnvAria2c is set or the binary runs as ShimName, act
// as an aria2c stand-in (honours --rpc-listen-port / --rpc-secret, exits on
// aria2.shutdown) and exit. Call it first thing in TestMain.
func MaybeRunAria2c() {
	if os.Getenv(EnvAria2c) != "1" && filepath.Base(os.Args[0]) != ShimName {
		return
	}
	port, secret := 6800, ""
	for _, arg := range os.Args[1:] {
		if v, ok := strings.CutPrefix(arg, "--rpc-listen-port="); ok {
			port, _ = strconv.Atoi(v)
		} else if v, ok := strings.CutPrefix(arg, "--rpc-secret="); ok {
			secret = v
		}
	}
	f := New(secret)
	f.Seed(false)
	done := make(chan struct{})
	var once sync.Once
	f.OnShutdown = func() { once.Do(func() { close(done) }) }
	if err := f.Listen(port); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("fake aria2c listening on port %d\n", port)
	sig := make(chan os.Signal, 1)
	notify(sig)
	select {
	case <-done:
	case <-sig:
	}
	f.Close()
	os.Exit(0)
}
