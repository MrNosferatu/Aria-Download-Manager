// Package relay routes the phone link's encrypted envelopes between the
// manager and the Android agent, and keeps them in a SQLite mailbox while
// the receiver is offline (docs/protocol/remote-agent.md §5). It only ever
// sees device ids, message ids and sizes.
package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/blake2b"
	_ "modernc.org/sqlite"
)

// Constants.
const (
	Path        = "/adm/relay"
	AuthTimeout = 10 * time.Second
	MaxEnvelope = 1024 * 1024
	IDLen       = 16
	Heartbeat   = 30 * time.Second
)

// DeviceID is base32(blake2b(pk, 10 bytes)), lowercase, no padding.
func DeviceID(pk []byte) string {
	h, _ := blake2b.New(10, nil)
	h.Write(pk)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(h.Sum(nil)))
}

func isID(v any) bool {
	s, ok := v.(string)
	if !ok || utf8.RuneCountInString(s) != IDLen {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// Settings of the mailbox and access.
type Settings struct {
	TTL         time.Duration
	MaxBytes    int64
	MaxMessages int64
	Token       string
}

// DefaultSettings: a week, 50 MiB, 10000 messages, no token.
func DefaultSettings() Settings {
	return Settings{TTL: 7 * 24 * time.Hour, MaxBytes: 50 * 1024 * 1024, MaxMessages: 10000}
}

// Mailbox is envelopes waiting for an offline device.
type Mailbox struct{ db *sql.DB }

// OpenMailbox at path (":memory:" for none on disk).
func OpenMailbox(path string) (*Mailbox, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		"CREATE TABLE IF NOT EXISTS mail (" +
			" seq INTEGER PRIMARY KEY AUTOINCREMENT," +
			" to_id TEXT NOT NULL, msg_id TEXT NOT NULL, from_id TEXT NOT NULL," +
			" created REAL NOT NULL, body TEXT NOT NULL," +
			" UNIQUE (to_id, msg_id))",
		"CREATE INDEX IF NOT EXISTS mail_to ON mail (to_id, seq)",
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Mailbox{db}, nil
}

func unix() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// Usage: messages and characters waiting for a device.
func (m *Mailbox) Usage(to string) (int64, int64) {
	var n, size int64
	_ = m.db.QueryRow("SELECT COUNT(*), COALESCE(SUM(LENGTH(body)), 0) FROM mail WHERE to_id = ?", to).Scan(&n, &size)
	return n, size
}

// Put stores one; false when the same message already waits.
func (m *Mailbox) Put(to, msgID, from, body string) bool {
	res, err := m.db.Exec("INSERT OR IGNORE INTO mail (to_id, msg_id, from_id, created, body) VALUES (?, ?, ?, ?, ?)",
		to, msgID, from, unix(), body)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// Waiting bodies for a device, oldest first.
func (m *Mailbox) Waiting(to string) []string {
	rows, err := m.db.Query("SELECT body FROM mail WHERE to_id = ? ORDER BY seq", to)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var b string
		if rows.Scan(&b) == nil {
			out = append(out, b)
		}
	}
	return out
}

// Delete handled messages.
func (m *Mailbox) Delete(to string, ids []string) int64 {
	var total int64
	for _, id := range ids {
		if res, err := m.db.Exec("DELETE FROM mail WHERE to_id = ? AND msg_id = ?", to, id); err == nil {
			n, _ := res.RowsAffected()
			total += n
		}
	}
	return total
}

// Expire mail older than ttl.
func (m *Mailbox) Expire(ttl time.Duration) int64 {
	res, err := m.db.Exec("DELETE FROM mail WHERE created < ?", unix()-ttl.Seconds())
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// Close the database.
func (m *Mailbox) Close() error { return m.db.Close() }

type conn struct {
	c      *websocket.Conn
	wmu    sync.Mutex
	mu     sync.Mutex
	closed bool
}

func (c *conn) send(data []byte) bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return false
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.c.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if err := c.c.WriteMessage(websocket.TextMessage, data); err != nil {
		go c.close("")
		return false
	}
	return true
}

func (c *conn) sendJSON(v any) bool { return c.send(dumps(v)) }

func (c *conn) close(message string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	c.wmu.Lock()
	_ = c.c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, message), time.Now().Add(time.Second))
	c.wmu.Unlock()
	_ = c.c.Close()
}

// dumps is Python's json.dumps: ", " and ": " separators, ASCII only.
func dumps(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	raw := bytes.TrimRight(buf.Bytes(), "\n")
	var out bytes.Buffer
	inStr, esc := false, false
	for _, r := range string(raw) {
		switch {
		case inStr:
			switch {
			case esc:
				esc = false
				out.WriteRune(r)
			case r == '\\':
				esc = true
				out.WriteRune(r)
			case r == '"':
				inStr = false
				out.WriteRune(r)
			case r > 0x7e:
				if r > 0xffff {
					r -= 0x10000
					fmt.Fprintf(&out, "\\u%04x\\u%04x", 0xd800+(r>>10), 0xdc00+(r&0x3ff))
				} else {
					fmt.Fprintf(&out, "\\u%04x", r)
				}
			default:
				out.WriteRune(r)
			}
		case r == '"':
			inStr = true
			out.WriteRune(r)
		case r == ',':
			out.WriteString(", ")
		case r == ':':
			out.WriteString(": ")
		default:
			out.WriteRune(r)
		}
	}
	return out.Bytes()
}

type peer struct {
	id       string
	ws       *conn
	draining bool
	pending  []string
	watching map[string]bool
}

// Relay routes envelopes.
type Relay struct {
	Mailbox  *Mailbox
	Settings Settings
	mu       sync.Mutex
	peers    map[string]*peer
	upgrader websocket.Upgrader
	cancel   context.CancelFunc
}

// New relay over a mailbox.
func New(mb *Mailbox, s Settings) *Relay {
	r := &Relay{Mailbox: mb, Settings: s, peers: map[string]*peer{},
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.mu.Lock()
				gone := r.Mailbox.Expire(r.Settings.TTL)
				r.mu.Unlock()
				if gone > 0 {
					log.Printf("INFO expired %d message(s)", gone)
				}
			}
		}
	}()
	return r
}

// Handler serves /adm/relay and /healthz.
func (r *Relay) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(Path, r.handle)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "405: Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

// Shutdown closes every connection and the mailbox.
func (r *Relay) Shutdown() {
	r.cancel()
	r.mu.Lock()
	peers := make([]*peer, 0, len(r.peers))
	for _, p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()
	for _, p := range peers {
		p.ws.close("shutdown")
	}
	r.mu.Lock()
	_ = r.Mailbox.Close()
	r.mu.Unlock()
}

func (r *Relay) presence(dev string, online bool) {
	r.mu.Lock()
	var to []*conn
	for _, p := range r.peers {
		if p.watching[dev] {
			to = append(to, p.ws)
		}
	}
	r.mu.Unlock()
	for _, c := range to {
		c.sendJSON(map[string]any{"t": "presence", "id": dev, "online": online})
	}
}

func (r *Relay) handle(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "405: Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	wsc, err := r.upgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	ws := &conn{c: wsc}
	wsc.SetReadLimit(MaxEnvelope + 4096)
	dev := r.auth(ws)
	if dev == "" {
		ws.close("")
		return
	}
	grace := Heartbeat + Heartbeat/2
	_ = wsc.SetReadDeadline(time.Now().Add(grace))
	wsc.SetPongHandler(func(string) error { return wsc.SetReadDeadline(time.Now().Add(grace)) })
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				ws.wmu.Lock()
				err := wsc.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
				ws.wmu.Unlock()
				if err != nil {
					ws.close("")
					return
				}
			}
		}
	}()

	p := &peer{id: dev, ws: ws, draining: true, watching: map[string]bool{}}
	r.mu.Lock()
	old := r.peers[dev]
	r.peers[dev] = p
	r.mu.Unlock()
	if old != nil {
		old.ws.close("replaced")
	} else {
		r.presence(dev, true)
	}
	log.Printf("INFO %s connected (%s)", dev, req.RemoteAddr)
	defer func() {
		r.mu.Lock()
		mine := r.peers[dev] == p
		if mine {
			delete(r.peers, dev)
		}
		r.mu.Unlock()
		if mine {
			r.presence(dev, false)
		}
		ws.close("")
		log.Printf("INFO %s disconnected", dev)
	}()

	r.drain(p)
	for {
		kind, data, err := wsc.ReadMessage()
		if err != nil {
			return
		}
		_ = wsc.SetReadDeadline(time.Now().Add(grace))
		if kind != websocket.TextMessage {
			continue
		}
		v, err := loads(data)
		if err != nil {
			ws.sendJSON(map[string]any{"t": "error", "message": "not JSON"})
			continue
		}
		if frame, ok := v.(map[string]any); ok {
			r.frame(p, frame, string(data))
		}
	}
}

func loads(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("extra data")
	}
	return v, nil
}

func (r *Relay) auth(ws *conn) string {
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	ws.sendJSON(map[string]any{"t": "challenge", "nonce": base64.StdEncoding.EncodeToString(nonce)})
	deny := func(msg string) string {
		ws.sendJSON(map[string]any{"t": "denied", "message": msg})
		return ""
	}
	_ = ws.c.SetReadDeadline(time.Now().Add(AuthTimeout))
	kind, data, err := ws.c.ReadMessage()
	if err != nil {
		var ne interface{ Timeout() bool }
		if errors.As(err, &ne) && ne.Timeout() {
			return deny("TimeoutError")
		}
		return deny(err.Error())
	}
	var frame map[string]any
	if kind == websocket.TextMessage {
		v, err := loads(data)
		if err != nil {
			return deny(err.Error())
		}
		frame, _ = v.(map[string]any)
	} else {
		frame = map[string]any{}
	}
	if frame == nil || frame["t"] != "auth" {
		return deny("expected auth")
	}
	if r.Settings.Token != "" {
		tok := ""
		if t, ok := frame["token"]; ok {
			tok = pyStr(t)
		}
		if !hmac.Equal([]byte(tok), []byte(r.Settings.Token)) {
			return deny("bad token")
		}
	}
	pkS, ok := frame["pk"]
	if !ok {
		return deny("'pk'")
	}
	pkStr, ok := pkS.(string)
	if !ok {
		return deny("argument should be a bytes-like object or ASCII string, not '" + pyType(pkS) + "'")
	}
	pk, err := base64.StdEncoding.DecodeString(pkStr)
	if err != nil {
		return deny("Incorrect padding")
	}
	if len(pk) != ed25519.PublicKeySize {
		return deny("The key must be exactly 32 bytes long")
	}
	sigV, ok := frame["sig"]
	if !ok {
		return deny("'sig'")
	}
	sigStr, ok := sigV.(string)
	if !ok {
		return deny("argument should be a bytes-like object or ASCII string, not '" + pyType(sigV) + "'")
	}
	sig, err := base64.StdEncoding.DecodeString(sigStr)
	if err != nil {
		return deny("Incorrect padding")
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pk, nonce, sig) {
		return deny("Signature was forged or corrupt")
	}
	_ = ws.c.SetReadDeadline(time.Time{})
	dev := DeviceID(pk)
	ws.sendJSON(map[string]any{"t": "ok", "id": dev})
	return dev
}

func pyType(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case json.Number:
		if strings.ContainsAny(v.(json.Number).String(), ".eE") {
			return "float"
		}
		return "int"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	}
	return "str"
}

func pyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	}
	return string(dumps(v))
}

// pyRepr of a JSON value, for the "unknown frame" message.
func pyRepr(v any) string {
	if s, ok := v.(string); ok {
		q := "'"
		if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
			q = `"`
		}
		s = strings.ReplaceAll(s, `\`, `\\`)
		if q == "'" {
			s = strings.ReplaceAll(s, "'", `\'`)
		}
		return q + s + q
	}
	return pyStr(v)
}

func (r *Relay) drain(p *peer) {
	r.mu.Lock()
	r.Mailbox.Expire(r.Settings.TTL)
	waiting := r.Mailbox.Waiting(p.id)
	r.mu.Unlock()
	for _, body := range waiting {
		if !p.ws.send([]byte(body)) {
			return
		}
	}
	for {
		r.mu.Lock()
		if len(p.pending) == 0 {
			p.draining = false
			r.mu.Unlock()
			return
		}
		body := p.pending[0]
		p.pending = p.pending[1:]
		r.mu.Unlock()
		if !p.ws.send([]byte(body)) {
			return
		}
	}
}

func (r *Relay) frame(p *peer, frame map[string]any, raw string) {
	kind := frame["t"]
	switch kind {
	case "env":
		r.route(p, frame["env"], raw)
	case "del":
		var ids []string
		if l, ok := frame["ids"].([]any); ok {
			for _, i := range l {
				if s, ok := i.(string); ok {
					ids = append(ids, s)
				}
			}
		}
		if len(ids) > 0 {
			r.mu.Lock()
			r.Mailbox.Delete(p.id, ids)
			r.mu.Unlock()
		}
	case "watch":
		var ids []string
		seen := map[string]bool{}
		if l, ok := frame["ids"].([]any); ok {
			for _, i := range l {
				if isID(i) && !seen[i.(string)] {
					seen[i.(string)] = true
					ids = append(ids, i.(string))
				}
			}
		}
		r.mu.Lock()
		online := map[string]bool{}
		for _, id := range ids {
			p.watching[id] = true
			_, online[id] = r.peers[id]
		}
		r.mu.Unlock()
		for _, id := range ids {
			p.ws.sendJSON(map[string]any{"t": "presence", "id": id, "online": online[id]})
		}
	case "unwatch":
		if l, ok := frame["ids"].([]any); ok {
			r.mu.Lock()
			for _, i := range l {
				if s, ok := i.(string); ok {
					delete(p.watching, s)
				}
			}
			r.mu.Unlock()
		}
	default:
		p.ws.sendJSON(map[string]any{"t": "error", "message": "unknown frame " + pyRepr(kind)})
	}
}

func (r *Relay) route(sender *peer, envV any, raw string) {
	env, ok := envV.(map[string]any)
	if !ok {
		sender.ws.sendJSON(map[string]any{"t": "error", "message": "env missing"})
		return
	}
	msgID, to := env["id"], env["to"]
	if from, ok := env["from"].(string); !ok || from != sender.id {
		sender.ws.sendJSON(map[string]any{"t": "error", "id": msgID, "message": "from is not you"})
		return
	}
	id, isStr := msgID.(string)
	if !isID(to) || !isStr || id == "" {
		sender.ws.sendJSON(map[string]any{"t": "error", "id": msgID, "message": "bad to or id"})
		return
	}
	size := int64(utf8.RuneCountInString(raw))
	if size > MaxEnvelope {
		sender.ws.sendJSON(map[string]any{"t": "error", "id": msgID, "message": "too large"})
		return
	}
	toID := to.(string)
	r.mu.Lock()
	target := r.peers[toID]
	if target != nil && target.draining {
		target.pending = append(target.pending, raw)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if target != nil && target.ws.send([]byte(raw)) {
		return
	}
	if eph, ok := env["eph"]; ok && truthy(eph) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	count, used := r.Mailbox.Usage(toID)
	if count >= r.Settings.MaxMessages || used+size > r.Settings.MaxBytes {
		go sender.ws.sendJSON(map[string]any{"t": "full", "id": msgID, "to": toID})
		return
	}
	r.Mailbox.Put(toID, id, sender.id, raw)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}
