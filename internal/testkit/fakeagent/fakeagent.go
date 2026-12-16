// Package fakeagent is a stand-in for the Android agent, speaking
// docs/protocol/remote-agent.md: the reference for every message the phone
// must send or answer, in the order it does.
//
// It really downloads (honouring the job's headers, resuming with Range),
// listens on the LAN like the phone, and keeps a relay connection.
package fakeagent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/remote"
)

// Chunk is the size of one file.chunk.
const Chunk = 256 * 1024

// File is one file of a torrent the phone "downloads".
type File struct {
	Path string
	Data []byte
}

type wsConn struct {
	c      *websocket.Conn
	mu     sync.Mutex
	closed bool
}

func (w *wsConn) write(data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return net.ErrClosed
	}
	return w.c.WriteMessage(websocket.TextMessage, data)
}

func (w *wsConn) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	_ = w.c.Close()
}

func (w *wsConn) isClosed() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.closed }

type task struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Received is one payload the phone got, and how.
type Received struct{ Type, Via string }

// Agent is the fake phone. Every field is guarded by its lock: use Do.
type Agent struct {
	mu sync.Mutex

	Me              *remote.Identity
	Folder          string
	Relay, Token    string
	Name            string
	AutoAccept      bool
	Code            string
	Port            int
	Managers        map[string]*remote.Channel
	Jobs            map[string]map[string]any
	Rev             int
	Received        []Received
	DeleteAfterCopy bool
	// DropGets: this many file.get go unanswered (a link lost mid-copy).
	DropGets int
	Features []string
	// Torrents: link -> its files, what a torrent link "downloads".
	Torrents map[string][]File
	// Delay after each 64 KiB written, to slow a download down.
	Delay time.Duration

	lanWS     map[string]*wsConn
	relayWS   *wsConn
	tasks     map[string]*task
	lanLn     net.Listener
	lanSrv    *http.Server
	relayStop context.CancelFunc
	relayDone chan struct{}
	http      *http.Client
}

func newCode() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
	return fmt.Sprintf("%06d", n.Int64())
}

// New phone with its files under folder.
func New(folder, relay, token, name string) *Agent {
	_ = os.MkdirAll(folder, 0o755)
	if name == "" {
		name = "Test phone"
	}
	return &Agent{Me: remote.GenerateIdentity(), Folder: folder, Relay: relay, Token: token, Name: name,
		AutoAccept: true, Code: newCode(), Managers: map[string]*remote.Channel{},
		Jobs: map[string]map[string]any{}, Features: []string{"jobs", "copy", "torrent"},
		Torrents: map[string][]File{}, lanWS: map[string]*wsConn{}, tasks: map[string]*task{},
		http: &http.Client{}}
}

// Do runs fn under the agent's lock.
func (a *Agent) Do(fn func()) { a.mu.Lock(); defer a.mu.Unlock(); fn() }

// HasManager: does the phone know this computer?
func (a *Agent) HasManager(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.Managers[id]
	return ok
}

// ManagerCount is how many computers it is paired with.
func (a *Agent) ManagerCount() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.Managers) }

// Job is a copy of one job, or nil.
func (a *Agent) Job(id string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if j, ok := a.Jobs[id]; ok {
		out := map[string]any{}
		for k, v := range j {
			out[k] = v
		}
		return out
	}
	return nil
}

// JobNamed is the first job with that name, or nil.
func (a *Agent) JobNamed(name string) map[string]any {
	a.mu.Lock()
	var id string
	for k, j := range a.Jobs {
		if j["name"] == name {
			id = k
		}
	}
	a.mu.Unlock()
	return a.Job(id)
}

// Got: did a payload of this type arrive this way?
func (a *Agent) Got(kind, via string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.Received {
		if r.Type == kind && r.Via == via {
			return true
		}
	}
	return false
}

// ---- lifecycle

// Start on a LAN port, and the relay when there is one.
func (a *Agent) Start(port int) error {
	a.mu.Lock()
	a.Port = port
	a.mu.Unlock()
	if err := a.StartLAN(); err != nil {
		return err
	}
	if a.Relay != "" {
		a.startRelay()
	}
	return nil
}

// StartLAN listens for the manager's LAN connection.
func (a *Agent) StartLAN() error {
	a.mu.Lock()
	port := a.Port
	a.mu.Unlock()
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(remote.LanPath, a.lanHandler)
	srv := &http.Server{Handler: mux}
	a.mu.Lock()
	a.lanLn, a.lanSrv = ln, srv
	a.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// StopLAN: the phone left the network.
func (a *Agent) StopLAN() {
	a.mu.Lock()
	conns := a.lanWS
	a.lanWS = map[string]*wsConn{}
	srv := a.lanSrv
	a.lanSrv, a.lanLn = nil, nil
	a.mu.Unlock()
	for _, ws := range conns {
		ws.close()
	}
	if srv != nil {
		_ = srv.Close()
	}
}

// Stop everything.
func (a *Agent) Stop() {
	a.mu.Lock()
	for _, t := range a.tasks {
		t.cancel()
	}
	a.mu.Unlock()
	a.stopRelay()
	a.StopLAN()
}

// GoOffline: phone off (or no network): no LAN, no relay.
func (a *Agent) GoOffline() {
	a.stopRelay()
	a.StopLAN()
}

// GoOnline again, on the LAN too or only through the relay.
func (a *Agent) GoOnline(lan bool) error {
	if lan {
		if err := a.StartLAN(); err != nil {
			return err
		}
	}
	a.mu.Lock()
	running := a.relayStop != nil
	a.mu.Unlock()
	if a.Relay != "" && !running {
		a.startRelay()
	}
	return nil
}

// PairLink is the adm-pair link the phone shows.
func (a *Agent) PairLink() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	pk := base64.RawURLEncoding.EncodeToString(a.Me.PK)
	parts := []string{"id=" + a.Me.ID, "pk=" + pk, fmt.Sprintf("lan=127.0.0.1:%d", a.Port), "code=" + a.Code,
		"name=" + strings.ReplaceAll(a.Name, " ", "%20")}
	if a.Relay != "" {
		parts = append(parts, "relay="+a.Relay)
	}
	if a.Token != "" {
		parts = append(parts, "token="+a.Token)
	}
	return "adm-pair:1?" + strings.Join(parts, "&")
}

// Join: the phone scanned a computer's adm-join QR and hands it this phone's
// pairing link, over the LAN (a POST: its status, 0 when nothing answered)
// or the relay (a pair.offer: 0).
func (a *Agent) Join(qrLink, via string) int {
	q := qrLink[strings.Index(qrLink, "?")+1:]
	query, _ := url.ParseQuery(q)
	pk, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(query.Get("pk"), "="))
	if err != nil {
		return 0
	}
	body := map[string]any{"secret": query.Get("secret"), "link": a.PairLink()}
	if via == "lan" {
		last := 0
		raw, _ := json.Marshal(body)
		client := &http.Client{Timeout: 3 * time.Second}
		for _, address := range strings.Split(query.Get("lan"), ",") {
			if address == "" {
				continue
			}
			res, err := client.Post("http://"+address+remote.JoinPath, "application/json", bytes.NewReader(raw))
			if err != nil {
				continue
			}
			res.Body.Close()
			last = res.StatusCode
			if last == 200 {
				return 200
			}
		}
		return last
	}
	ch, err := remote.NewChannel(a.Me, pk)
	if err != nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.put(remote.DeviceID(pk), ch.Send("pair.offer", body, false, true), false)
	return 0
}

// ---- transport

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func (a *Agent) lanHandler(w http.ResponseWriter, r *http.Request) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(4 * 1024 * 1024)
	ws := &wsConn{c: c}
	peer := ""
	defer func() {
		a.mu.Lock()
		if peer != "" && a.lanWS[peer] == ws {
			delete(a.lanWS, peer)
		}
		a.mu.Unlock()
		ws.close()
	}()
	for {
		kind, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		var frame map[string]any
		if json.Unmarshal(data, &frame) != nil || frame["t"] != "env" {
			continue
		}
		env, ok := frame["env"].(map[string]any)
		if !ok {
			continue
		}
		peer, _ = env["from"].(string)
		a.mu.Lock()
		a.lanWS[peer] = ws
		a.onEnv(env, "lan")
		a.mu.Unlock()
	}
}

func wsURL(u string) string {
	if rest, ok := strings.CutPrefix(u, "http://"); ok {
		return "ws://" + rest
	}
	if rest, ok := strings.CutPrefix(u, "https://"); ok {
		return "wss://" + rest
	}
	return u
}

func (a *Agent) startRelay() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.mu.Lock()
	a.relayStop, a.relayDone = cancel, done
	a.mu.Unlock()
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a.relayOnce(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
		}
	}()
}

func (a *Agent) stopRelay() {
	a.mu.Lock()
	stop, done, ws := a.relayStop, a.relayDone, a.relayWS
	a.relayStop, a.relayDone = nil, nil
	a.mu.Unlock()
	if stop == nil {
		return
	}
	stop()
	if ws != nil {
		ws.close()
	}
	<-done
}

func (a *Agent) relayOnce(ctx context.Context) {
	c, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL(a.Relay), nil)
	if err != nil {
		return
	}
	ws := &wsConn{c: c}
	defer func() {
		a.mu.Lock()
		if a.relayWS == ws {
			a.relayWS = nil
		}
		a.mu.Unlock()
		ws.close()
	}()
	stop := context.AfterFunc(ctx, ws.close)
	defer stop()
	var challenge map[string]any
	if c.ReadJSON(&challenge) != nil {
		return
	}
	nonce, err := base64.StdEncoding.DecodeString(fmt.Sprint(challenge["nonce"]))
	if err != nil {
		return
	}
	auth, _ := json.Marshal(map[string]any{"t": "auth", "pk": remote.B64(a.Me.PK), "token": a.Token,
		"sig": remote.B64(a.Me.Sign(nonce))})
	if ws.write(auth) != nil {
		return
	}
	var ok map[string]any
	if c.ReadJSON(&ok) != nil || ok["t"] != "ok" {
		return
	}
	a.mu.Lock()
	a.relayWS = ws
	// Connected again: whatever the managers have not acked goes out.
	for _, ch := range a.Managers {
		for _, env := range ch.Resend() {
			a.put(ch.PeerID, env, false)
		}
	}
	a.mu.Unlock()
	for {
		kind, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		var frame map[string]any
		if json.Unmarshal(data, &frame) != nil || frame["t"] != "env" {
			continue
		}
		env, _ := frame["env"].(map[string]any)
		if env == nil {
			continue
		}
		a.mu.Lock()
		a.onEnv(env, "relay")
		a.mu.Unlock()
		del, _ := json.Marshal(map[string]any{"t": "del", "ids": []any{env["id"]}})
		_ = ws.write(del)
	}
}

// put sends one envelope: on the LAN when connected there, else the relay.
// Called with the lock held.
func (a *Agent) put(managerID string, env map[string]any, lanOnly bool) bool {
	frame, _ := json.Marshal(map[string]any{"t": "env", "env": env})
	if ws, ok := a.lanWS[managerID]; ok && !ws.isClosed() {
		return ws.write(frame) == nil
	}
	if lanOnly || a.relayWS == nil || a.relayWS.isClosed() {
		return false
	}
	return a.relayWS.write(frame) == nil
}

// Send a payload to one computer (lock held).
func (a *Agent) Send(managerID, kind string, body map[string]any, eph bool) {
	ch, ok := a.Managers[managerID]
	if !ok {
		return
	}
	a.put(managerID, ch.Send(kind, body, eph, false), false)
}

func (a *Agent) broadcast(kind string, body map[string]any, eph bool) {
	for id := range a.Managers {
		a.Send(id, kind, body, eph)
	}
}

// Hello says hello again to every computer (as after a restart or a move).
func (a *Agent) Hello() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id := range a.Managers {
		a.Send(id, "hello", a.helloBody(), true)
	}
}

func (a *Agent) helloBody() map[string]any {
	return map[string]any{"name": a.Name, "lan": fmt.Sprintf("127.0.0.1:%d", a.Port), "version": "fake",
		"features": a.Features, "free_bytes": int64(1e12)}
}

// ---- receiving (lock held)

func (a *Agent) onEnv(env map[string]any, via string) {
	sender, _ := env["from"].(string)
	ch, known := a.Managers[sender]
	if !known {
		// Unknown: only a pairing request, carrying its key, is opened.
		pk := remote.SenderPK(env)
		if pk == nil {
			return
		}
		var err error
		if ch, err = remote.NewChannel(a.Me, pk); err != nil {
			return
		}
		ready, acks, err := ch.Receive(env)
		if err != nil {
			return
		}
		for _, ack := range acks {
			a.put(sender, ack, false)
		}
		for _, p := range ready {
			if p["type"] == "pair.request" {
				body, _ := p["body"].(map[string]any)
				a.pair(ch, body, via)
			}
		}
		return
	}
	ready, acks, err := ch.Receive(env)
	if err != nil {
		return
	}
	for _, ack := range acks {
		a.put(sender, ack, false)
	}
	for _, p := range ready {
		kind, _ := p["type"].(string)
		body, _ := p["body"].(map[string]any)
		a.Received = append(a.Received, Received{kind, via})
		a.handle(sender, kind, body)
	}
}

func (a *Agent) pair(ch *remote.Channel, body map[string]any, via string) {
	a.Received = append(a.Received, Received{"pair.request", via})
	if body["code"] != a.Code || !a.AutoAccept {
		a.put(ch.PeerID, ch.Send("pair.reject", map[string]any{"reason": "wrong code"}, false, false), false)
		return
	}
	a.Managers[ch.PeerID] = ch
	a.Code = newCode() // single use
	a.put(ch.PeerID, ch.Send("pair.accept", map[string]any{"name": a.Name}, false, false), false)
}

func str(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func (a *Agent) handle(mid, kind string, body map[string]any) {
	switch kind {
	case "hello":
		a.Send(mid, "hello", a.helloBody(), true)
	case "sync.request":
		jobs := []any{}
		for _, j := range a.Jobs {
			jobs = append(jobs, public(j))
		}
		a.Send(mid, "sync.snapshot", map[string]any{"rev": a.Rev, "jobs": jobs,
			"agent": map[string]any{"free_bytes": int64(1e12)}}, true)
	case "job.add":
		a.add(mid, body)
	case "cmd.pause", "cmd.resume", "cmd.cancel", "cmd.remove":
		ids, _ := body["job_ids"].([]any)
		for _, id := range ids {
			a.command(mid, kind, str(id), body)
		}
	case "cmd.refresh":
		if job, ok := a.Jobs[str(body["job_id"])]; ok {
			job["url"] = body["url"]
			job["headers"] = orMap(body["headers"])
			a.start(job)
		}
	case "file.get":
		if a.DropGets > 0 {
			a.DropGets--
			return
		}
		go a.serveFile(mid, body)
	case "file.done":
		if job, ok := a.Jobs[str(body["job_id"])]; ok && body["ok"] == true && a.DeleteAfterCopy {
			_ = os.Remove(str(job["path"]))
		}
	case "pair.revoke":
		delete(a.Managers, mid)
	}
}

func orMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func nowMS() int64 { return time.Now().UnixMilli() }

// ---- jobs (lock held)

func (a *Agent) add(mid string, body map[string]any) {
	jobID := str(body["job_id"])
	if jobID == "" || str(body["url"]) == "" {
		a.Send(mid, "job.rejected", map[string]any{"job_id": body["job_id"], "code": "bad_request", "message": "no url"}, false)
		return
	}
	if _, ok := a.Jobs[jobID]; ok {
		a.Send(mid, "job.accepted", map[string]any{"job_id": jobID}, false)
		return
	}
	if body["kind"] == "torrent" {
		a.addTorrent(mid, body)
		return
	}
	name := str(body["name"])
	if name == "" {
		name = strings.TrimRight(strings.SplitN(str(body["url"]), "?", 2)[0], "/")
	}
	name = path.Base(name)
	if name == "" || name == "." || name == "/" {
		name = jobID
	}
	folder := filepath.Join(a.Folder, str(body["folder"]))
	_ = os.MkdirAll(folder, 0o755)
	total, _ := strconv.ParseInt(str(body["size"]), 10, 64)
	job := map[string]any{"job_id": jobID, "added_by": mid, "name": name, "url": body["url"],
		"headers": orMap(body["headers"]), "folder": str(body["folder"]), "path": filepath.Join(folder, name),
		"status": "queued", "error": nil, "total": total, "done": int64(0), "speed_limit": 0,
		"position": len(a.Jobs), "added_at": nowMS(), "finished_at": nil, "sha256": nil}
	a.Jobs[jobID] = job
	a.Send(mid, "job.accepted", map[string]any{"job_id": jobID}, false)
	a.state(job)
	if start, ok := body["start"]; !ok || start == true {
		a.start(job)
	}
}

func (a *Agent) addTorrent(mid string, body map[string]any) {
	content, ok := a.Torrents[str(body["url"])]
	if !ok {
		a.Send(mid, "job.rejected", map[string]any{"job_id": body["job_id"], "code": "torrent", "message": "unknown"}, false)
		return
	}
	wanted := map[string]bool{}
	if files, ok := body["files"].([]any); ok && len(files) > 0 {
		for _, f := range files {
			wanted[str(f)] = true
		}
	} else {
		for _, f := range content {
			wanted[f.Path] = true
		}
	}
	folder := filepath.Join(a.Folder, str(body["folder"]))
	var total int64
	files := []any{}
	for _, f := range content {
		if !wanted[f.Path] {
			continue
		}
		p := filepath.Join(folder, f.Path)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, f.Data, 0o644)
		total += int64(len(f.Data))
		files = append(files, map[string]any{"path": f.Path, "size": len(f.Data)})
	}
	name := strings.SplitN(content[0].Path, "/", 2)[0]
	job := map[string]any{"job_id": body["job_id"], "added_by": mid, "name": name, "url": body["url"],
		"headers": map[string]any{}, "folder": str(body["folder"]), "path": filepath.Join(folder, name),
		"status": "done", "error": nil, "total": total, "done": total, "speed_limit": 0, "position": len(a.Jobs),
		"added_at": nowMS(), "finished_at": nowMS(), "sha256": nil, "kind": "torrent", "files": files, "base": folder}
	a.Jobs[str(body["job_id"])] = job
	a.Send(mid, "job.accepted", map[string]any{"job_id": body["job_id"]}, false)
	a.state(job)
}

func public(job map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range job {
		if k != "headers" && k != "base" {
			out[k] = v
		}
	}
	return out
}

func (a *Agent) state(job map[string]any) {
	a.Rev++
	a.broadcast("job.state", public(job), false)
}

// State announces a job's state (lock held), e.g. one set up by a test.
func (a *Agent) State(job map[string]any) { a.state(job) }

func (a *Agent) start(job map[string]any) {
	id := str(job["job_id"])
	if old, ok := a.tasks[id]; ok {
		a.wait(old)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &task{cancel: cancel, done: make(chan struct{})}
	a.tasks[id] = t
	go func() {
		defer close(t.done)
		a.download(ctx, job)
	}()
}

// wait cancels a task and waits for it, letting go of the lock meanwhile.
func (a *Agent) wait(t *task) {
	t.cancel()
	a.mu.Unlock()
	<-t.done
	a.mu.Lock()
}

func (a *Agent) download(ctx context.Context, job map[string]any) {
	a.mu.Lock()
	if ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	job["status"], job["error"] = "active", nil
	a.state(job)
	p := str(job["path"])
	u := str(job["url"])
	headers := map[string]string{}
	for k, v := range orMap(job["headers"]) {
		headers[k] = str(v)
	}
	delay := a.Delay
	a.mu.Unlock()

	var have int64
	if st, err := os.Stat(p); err == nil {
		have = st.Size()
	}
	if have > 0 {
		headers["Range"] = fmt.Sprintf("bytes=%d-", have)
	}
	fail := func(code, msg string) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if ctx.Err() == nil {
			job["status"] = "error"
			job["error"] = map[string]any{"code": code, "message": msg}
			a.state(job)
		}
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		fail("network", err.Error())
		return
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			fail("network", err.Error())
		}
		return
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		fail(fmt.Sprintf("http_%d", res.StatusCode), fmt.Sprintf("the server answered %d", res.StatusCode))
		return
	}
	if res.StatusCode != 206 {
		have = 0
	}
	length, _ := strconv.ParseInt(res.Header.Get("Content-Length"), 10, 64)
	a.mu.Lock()
	job["total"] = have + length
	job["done"] = have
	a.mu.Unlock()
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if have > 0 {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	fh, err := os.OpenFile(p, flags, 0o644)
	if err != nil {
		fail("storage", err.Error())
		return
	}
	started, startDone, last := time.Now(), have, time.Time{}
	buf := make([]byte, 64*1024)
	for {
		n, rerr := io.ReadFull(res.Body, buf)
		if n > 0 {
			_, _ = fh.Write(buf[:n])
			a.mu.Lock()
			if ctx.Err() != nil {
				a.mu.Unlock()
				fh.Close()
				return
			}
			done := job["done"].(int64) + int64(n)
			job["done"] = done
			if time.Since(last) >= 200*time.Millisecond {
				last = time.Now()
				speed := int64(float64(done-startDone) / max(time.Since(started).Seconds(), 0.001))
				a.broadcast("job.progress", map[string]any{"job_id": job["job_id"], "done": done,
					"total": job["total"], "speed": speed, "eta": nil, "conns": 1}, true)
			}
			delay = a.Delay
			a.mu.Unlock()
			if delay > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(delay):
				}
			}
		}
		if rerr != nil {
			fh.Close()
			if ctx.Err() != nil {
				return
			}
			if rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
				fail("network", rerr.Error())
				return
			}
			break
		}
	}
	data, _ := os.ReadFile(p)
	sum := sha256.Sum256(data)
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	job["status"], job["finished_at"] = "done", nowMS()
	job["sha256"] = hex.EncodeToString(sum[:])
	a.state(job)
}

func (a *Agent) command(mid, kind, jobID string, body map[string]any) {
	job, ok := a.Jobs[jobID]
	if !ok {
		a.Send(mid, "error", map[string]any{"code": "unknown_job", "message": jobID}, false)
		return
	}
	t := a.tasks[jobID]
	delete(a.tasks, jobID)
	if kind == "cmd.resume" {
		if t != nil {
			a.tasks[jobID] = t
		}
		if job["status"] == "paused" || job["status"] == "error" {
			a.start(job)
		}
		return
	}
	if t != nil {
		a.wait(t)
	}
	switch kind {
	case "cmd.pause":
		if job["status"] == "active" || job["status"] == "queued" {
			job["status"] = "paused"
			a.state(job)
		}
	case "cmd.cancel":
		if job["status"] != "done" {
			job["status"] = "cancelled"
		}
		if body["delete_file"] == true {
			_ = os.Remove(str(job["path"]))
		}
		a.state(job)
	case "cmd.remove":
		delete(a.Jobs, jobID)
		a.Rev++
		a.broadcast("job.removed", map[string]any{"job_id": jobID}, false)
	}
}

// ---- copy back

func (a *Agent) serveFile(mid string, body map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	job := a.Jobs[str(body["job_id"])]
	ch := a.Managers[mid]
	if ch == nil {
		return
	}
	if _, ok := a.lanWS[mid]; !ok {
		a.put(mid, ch.Send("error", map[string]any{"code": "lan_only", "message": "copy back works on the LAN only"}, false, false), false)
		return
	}
	if job == nil || job["status"] != "done" {
		a.put(mid, ch.Send("error", map[string]any{"code": "unknown_job", "message": "not finished"}, false, false), false)
		return
	}
	offset, _ := strconv.Atoi(str(body["offset"]))
	part, hasPart := body["file"]
	var data []byte
	if hasPart && part != nil {
		known := false
		files, _ := job["files"].([]any)
		for _, f := range files {
			known = known || str(orMap(f)["path"]) == str(part)
		}
		if !known {
			a.put(mid, ch.Send("error", map[string]any{"code": "unknown_file", "message": part}, false, false), false)
			return
		}
		data, _ = os.ReadFile(filepath.Join(str(job["base"]), str(part)))
	} else {
		data, _ = os.ReadFile(str(job["path"]))
	}
	with := func(m map[string]any) map[string]any {
		if hasPart && part != nil {
			m["file"] = part
		}
		return m
	}
	for pos := offset; pos < len(data); pos += Chunk {
		end := min(pos+Chunk, len(data))
		env := ch.Send("file.chunk", with(map[string]any{"job_id": job["job_id"], "offset": pos,
			"data": base64.StdEncoding.EncodeToString(data[pos:end])}), true, false)
		if !a.put(mid, env, true) {
			return
		}
	}
	sum := sha256.Sum256(data)
	a.put(mid, ch.Send("file.end", with(map[string]any{"job_id": job["job_id"], "size": len(data),
		"sha256": hex.EncodeToString(sum[:])}), true, false), true)
}
