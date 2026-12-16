package remote

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Link constants (§4, §5).
const (
	LanPath        = "/adm"
	AgentPort      = "7339" // the phone's, unless it says otherwise
	ConnectTimeout = 4 * time.Second
	LanRetry       = 20 * time.Second
	RelayRetryMax  = 60 * time.Second
)

// Link states, as the UIs show them.
const (
	LAN     = "lan"
	RELAY   = "relay"
	MAILBOX = "mailbox"
	OFFLINE = "offline"
)

// wsConn is one websocket with a single writer and a heartbeat.
type wsConn struct {
	c      *websocket.Conn
	wmu    sync.Mutex
	mu     sync.Mutex
	closed bool
	done   chan struct{}
}

func newWS(c *websocket.Conn, heartbeat time.Duration, limit int64) *wsConn {
	w := &wsConn{c: c, done: make(chan struct{})}
	c.SetReadLimit(limit)
	grace := heartbeat + heartbeat/2
	_ = c.SetReadDeadline(time.Now().Add(grace))
	c.SetPongHandler(func(string) error { return c.SetReadDeadline(time.Now().Add(grace)) })
	c.SetPingHandler(func(data string) error {
		_ = c.SetReadDeadline(time.Now().Add(grace))
		w.wmu.Lock()
		defer w.wmu.Unlock()
		return c.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(5*time.Second))
	})
	go func() {
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-t.C:
				w.wmu.Lock()
				err := c.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
				w.wmu.Unlock()
				if err != nil {
					w.Close()
					return
				}
			}
		}
	}()
	return w
}

func (w *wsConn) Closed() bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *wsConn) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	close(w.done)
	w.mu.Unlock()
	w.wmu.Lock()
	_ = w.c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	w.wmu.Unlock()
	_ = w.c.Close()
}

func (w *wsConn) Send(data []byte) error {
	if w.Closed() {
		return errors.New("closed")
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	_ = w.c.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if err := w.c.WriteMessage(websocket.TextMessage, data); err != nil {
		go w.Close()
		return err
	}
	return nil
}

// Read returns the next text message; error when the connection ends.
func (w *wsConn) Read(grace time.Duration) ([]byte, error) {
	for {
		kind, data, err := w.c.ReadMessage()
		if err != nil {
			w.Close()
			return nil, err
		}
		_ = w.c.SetReadDeadline(time.Now().Add(grace))
		if kind == websocket.TextMessage {
			return data, nil
		}
	}
}

func dialer(timeout time.Duration) *websocket.Dialer {
	return &websocket.Dialer{Proxy: nil, HandshakeTimeout: timeout,
		NetDialContext: (&net.Dialer{Timeout: timeout}).DialContext}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "TimeoutError"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "TimeoutError"
	}
	return err.Error()
}

func envFrame(env map[string]any) []byte {
	return Dumps(map[string]any{"t": "env", "env": env})
}

// ------------------------------------------------------------------ relay hub

// RelayHub is this computer's one connection to one relay.
type RelayHub struct {
	me    *Identity
	URL   string
	Token string

	mu        sync.Mutex
	links     map[string]*Link
	strangers func(env map[string]any)
	OnChange  func()
	ws        *wsConn
	online    map[string]bool
	lastError string
	cancel    context.CancelFunc
}

// NewRelayHub for a relay.
func NewRelayHub(me *Identity, url, token string) *RelayHub {
	return &RelayHub{me: me, URL: url, Token: token, links: map[string]*Link{}, online: map[string]bool{}, OnChange: func() {}}
}

// Connected to the relay now.
func (h *RelayHub) Connected() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ws != nil && !h.ws.Closed()
}

// Wanted: links or a stranger listener use it.
func (h *RelayHub) Wanted() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.links) > 0 || h.strangers != nil
}

// SetStrangers installs (or with nil removes) the listener for unknown senders.
func (h *RelayHub) SetStrangers(fn func(env map[string]any)) {
	h.mu.Lock()
	h.strangers = fn
	h.mu.Unlock()
}

// Online reports whether the relay says this phone is connected.
func (h *RelayHub) Online(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.online[id]
}

// LastError of the relay connection.
func (h *RelayHub) LastError() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastError
}

// Start connecting (once).
func (h *RelayHub) Start() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go h.loop(ctx)
}

// Stop the connection.
func (h *RelayHub) Stop() {
	h.mu.Lock()
	cancel, ws := h.cancel, h.ws
	h.cancel, h.ws = nil, nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if ws != nil {
		ws.Close()
	}
}

// Add a phone's link.
func (h *RelayHub) Add(l *Link) {
	h.mu.Lock()
	h.links[l.PhoneID] = l
	h.mu.Unlock()
	h.Start()
	h.mu.Lock()
	ws := h.ws
	h.mu.Unlock()
	if ws != nil && !ws.Closed() {
		_ = ws.Send(Dumps(map[string]any{"t": "watch", "ids": []string{l.PhoneID}}))
		l.relayUp()
	}
}

// Remove a phone's link.
func (h *RelayHub) Remove(l *Link) {
	h.mu.Lock()
	if h.links[l.PhoneID] == l {
		delete(h.links, l.PhoneID)
	}
	h.mu.Unlock()
}

// Send a frame; false when not connected.
func (h *RelayHub) Send(frame []byte) bool {
	h.mu.Lock()
	ws := h.ws
	h.mu.Unlock()
	if ws == nil || ws.Closed() {
		return false
	}
	return ws.Send(frame) == nil
}

func (h *RelayHub) linkList() []*Link {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*Link, 0, len(h.links))
	for _, l := range h.links {
		out = append(out, l)
	}
	return out
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (h *RelayHub) loop(ctx context.Context) {
	delay := time.Second
	for ctx.Err() == nil {
		ws, err := h.connect(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			msg := "relay: " + errText(err)
			h.mu.Lock()
			h.lastError = msg
			h.mu.Unlock()
			for _, l := range h.linkList() {
				l.setError(msg)
			}
			if !sleepCtx(ctx, delay) {
				return
			}
			delay = min(RelayRetryMax, delay*2)
			continue
		}
		delay = time.Second
		h.mu.Lock()
		h.ws = ws
		h.online = map[string]bool{}
		ids := make([]string, 0, len(h.links))
		for id := range h.links {
			ids = append(ids, id)
		}
		h.mu.Unlock()
		if ctx.Err() != nil {
			ws.Close()
			return
		}
		if len(ids) > 0 {
			_ = ws.Send(Dumps(map[string]any{"t": "watch", "ids": ids}))
		}
		h.OnChange()
		for _, l := range h.linkList() {
			l.OnChange()
		}
		for _, l := range h.linkList() {
			l.relayUp()
		}
		h.read(ws)
		h.mu.Lock()
		if h.ws == ws {
			h.ws = nil
		}
		h.online = map[string]bool{}
		h.mu.Unlock()
		h.OnChange()
		for _, l := range h.linkList() {
			l.OnChange()
		}
		if !sleepCtx(ctx, time.Second) {
			return
		}
	}
}

func (h *RelayHub) connect(ctx context.Context) (*wsConn, error) {
	cctx, cancel := context.WithTimeout(ctx, ConnectTimeout*2)
	defer cancel()
	c, _, err := dialer(ConnectTimeout*2).DialContext(cctx, wsURL(h.URL), nil)
	if err != nil {
		return nil, err
	}
	ws := newWS(c, 30*time.Second, 2*1024*1024)
	ok, err := h.auth(ws)
	if err != nil || !ok {
		ws.Close()
		if err == nil {
			h.mu.Lock()
			msg := h.lastError
			h.mu.Unlock()
			if msg == "" {
				msg = "relay refused us"
			}
			err = errors.New(msg)
		}
		return nil, err
	}
	return ws, nil
}

func readJSON(ws *wsConn, timeout time.Duration) (map[string]any, error) {
	_ = ws.c.SetReadDeadline(time.Now().Add(timeout))
	data, err := ws.Read(timeout)
	if err != nil {
		return nil, err
	}
	v, err := pyx.Loads(data)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("not an object")
	}
	return m, nil
}

func (h *RelayHub) auth(ws *wsConn) (bool, error) {
	challenge, err := readJSON(ws, ConnectTimeout*2)
	if err != nil {
		return false, err
	}
	s, _ := challenge["nonce"].(string)
	nonce, err := UnB64(s)
	if err != nil {
		return false, err
	}
	if err := ws.Send(Dumps(map[string]any{"t": "auth", "pk": B64(h.me.PK), "sig": B64(h.me.Sign(nonce)), "token": h.Token})); err != nil {
		return false, err
	}
	answer, err := readJSON(ws, ConnectTimeout*2)
	if err != nil {
		return false, err
	}
	_ = ws.c.SetReadDeadline(time.Now().Add(45 * time.Second))
	if answer["t"] != "ok" {
		m := "denied"
		if pyx.Truthy(answer["message"]) {
			m = pyx.Str(answer["message"])
		}
		h.mu.Lock()
		h.lastError = "relay: " + m
		h.mu.Unlock()
		return false, nil
	}
	return true, nil
}

func (h *RelayHub) read(ws *wsConn) {
	for {
		data, err := ws.Read(45 * time.Second)
		if err != nil {
			return
		}
		v, err := pyx.Loads(data)
		if err != nil {
			continue
		}
		frame, ok := v.(map[string]any)
		if !ok {
			continue
		}
		switch frame["t"] {
		case "env":
			env, ok := frame["env"].(map[string]any)
			if !ok {
				continue
			}
			h.mu.Lock()
			from, _ := env["from"].(string)
			link := h.links[from]
			strangers := h.strangers
			h.mu.Unlock()
			handled := false
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("remote: message from %v failed: %v", env["from"], r)
						handled = true
					}
				}()
				if link != nil {
					link.OnEnv(env, RELAY)
					handled = true
				} else if strangers != nil {
					strangers(env)
					handled = true
				}
			}()
			if handled && pyx.Truthy(env["id"]) {
				_ = ws.Send(Dumps(map[string]any{"t": "del", "ids": []any{env["id"]}}))
			}
		case "presence":
			phone, ok := frame["id"].(string)
			if !ok {
				continue
			}
			on := pyx.Truthy(frame["online"])
			h.mu.Lock()
			if on {
				h.online[phone] = true
			} else {
				delete(h.online, phone)
			}
			link := h.links[phone]
			h.mu.Unlock()
			if link != nil {
				link.presence(on)
			}
		case "full":
			to, _ := frame["to"].(string)
			h.mu.Lock()
			link := h.links[to]
			h.mu.Unlock()
			if link != nil {
				link.setError("the phone's mailbox on the relay is full")
				link.OnChange()
			}
		}
	}
}

// ------------------------------------------------------------------ link

// Link is the connections to one paired phone.
type Link struct {
	me       *Identity
	PhoneID  string
	hub      *RelayHub
	OnEnv    func(env map[string]any, via string)
	OnUp     func(via string)
	OnChange func()

	mu        sync.Mutex
	lan       string
	lanWS     *wsConn
	wake      chan struct{}
	lastError string
	cancel    context.CancelFunc
}

// NewLink to a phone; hub may be nil.
func NewLink(me *Identity, phoneID, lan string, hub *RelayHub, onEnv func(map[string]any, string), onUp func(string), onChange func()) *Link {
	if onChange == nil {
		onChange = func() {}
	}
	return &Link{me: me, PhoneID: phoneID, lan: lan, hub: hub, OnEnv: onEnv, OnUp: onUp, OnChange: onChange, wake: make(chan struct{}, 1)}
}

// LastError of the link.
func (l *Link) LastError() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastError
}

func (l *Link) setError(msg string) {
	l.mu.Lock()
	l.lastError = msg
	l.mu.Unlock()
}

// State: lan, relay, mailbox or offline.
func (l *Link) State() string {
	l.mu.Lock()
	ws := l.lanWS
	l.mu.Unlock()
	if ws != nil && !ws.Closed() {
		return LAN
	}
	if l.hub != nil && l.hub.Connected() {
		if l.hub.Online(l.PhoneID) {
			return RELAY
		}
		return MAILBOX
	}
	return OFFLINE
}

func (l *Link) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// SetLan: the phone told us its LAN address: try it now.
func (l *Link) SetLan(address string) {
	l.mu.Lock()
	changed := address != "" && address != l.lan
	if changed {
		l.lan = address
	}
	l.mu.Unlock()
	if changed {
		l.poke()
	}
}

// PokeLan tries the LAN again now.
func (l *Link) PokeLan() { l.poke() }

// Start the link.
func (l *Link) Start() {
	l.mu.Lock()
	if l.cancel != nil {
		l.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = cancel
	l.mu.Unlock()
	go l.lanLoop(ctx)
	if l.hub != nil {
		go l.hub.Add(l)
	}
}

// Stop the link (does not wait for its reader).
func (l *Link) Stop() {
	if l.hub != nil {
		l.hub.Remove(l)
	}
	l.mu.Lock()
	cancel, ws := l.cancel, l.lanWS
	l.cancel, l.lanWS = nil, nil
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if ws != nil {
		ws.Close()
	}
}

func (l *Link) relayUp() {
	l.OnChange()
	l.OnUp(RELAY)
}

func (l *Link) presence(online bool) {
	l.OnChange()
	if online {
		l.poke()
	}
}

// Send one envelope on the best link: LAN, RELAY or "" (waits unacked).
func (l *Link) Send(env map[string]any) string {
	if env == nil {
		return ""
	}
	frame := envFrame(env)
	l.mu.Lock()
	ws := l.lanWS
	l.mu.Unlock()
	if ws != nil && !ws.Closed() && ws.Send(frame) == nil {
		return LAN
	}
	if l.hub != nil && l.hub.Send(frame) {
		return RELAY
	}
	return ""
}

// SendLan: LAN only (copy back).
func (l *Link) SendLan(env map[string]any) bool {
	l.mu.Lock()
	ws := l.lanWS
	l.mu.Unlock()
	if ws == nil || ws.Closed() || env == nil {
		return false
	}
	return ws.Send(envFrame(env)) == nil
}

func (l *Link) lanLoop(ctx context.Context) {
	rejected := map[string]time.Time{} // gateways that answered, but not as this phone
	for ctx.Err() == nil {
		l.mu.Lock()
		lan := l.lan
		l.mu.Unlock()
		used := lan != "" && l.useLan(ctx, lan, false, nil)
		if !used {
			for _, addr := range gatewayAddrs(lan) {
				if ctx.Err() == nil && addr != lan && time.Since(rejected[addr]) > guessRetry && l.useLan(ctx, addr, true, rejected) {
					break
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case <-l.wake:
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-time.After(LanRetry):
		}
	}
}

// useLan connects to addr and stays until it drops; false if it could not.
// A guessed address has to prove itself: a message from this phone, soon.
func (l *Link) useLan(ctx context.Context, addr string, guess bool, rejected map[string]time.Time) bool {
	cctx, cancel := context.WithTimeout(ctx, ConnectTimeout)
	c, _, err := dialer(ConnectTimeout).DialContext(cctx, fmt.Sprintf("ws://%s%s", addr, LanPath), http.Header{})
	cancel()
	if ctx.Err() != nil {
		if c != nil {
			c.Close()
		}
		return false
	}
	if err != nil {
		if !guess { // most gateways are just routers
			l.setError(fmt.Sprintf("LAN %s: %s", addr, errText(err)))
		}
		return false
	}
	ws := newWS(c, 20*time.Second, 4*1024*1024)
	var proven atomic.Bool
	if guess {
		t := time.AfterFunc(guessProof, func() {
			if !proven.Load() {
				ws.Close()
			}
		})
		defer t.Stop()
	}
	l.mu.Lock()
	l.lanWS = ws
	l.mu.Unlock()
	l.OnChange()
	l.OnUp(LAN)
	l.read(ws, func() { proven.Store(true) })
	l.mu.Lock()
	if l.lanWS == ws {
		l.lanWS = nil
	}
	l.mu.Unlock()
	l.OnChange()
	if guess && !proven.Load() {
		rejected[addr] = time.Now()
		return false
	}
	return true
}

// guessProof: how long a guessed address has to show it is the phone;
// guessRetry: how long before one that did not is tried again.
var guessProof, guessRetry = 8 * time.Second, 5 * time.Minute

// gatewayAddrs: a phone sharing its connection (hotspot, USB) is this
// computer's gateway, but says it has no LAN address, so it is tried there.
var gatewayAddrs = func(lan string) []string {
	raw, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil
	}
	port := AgentPort
	if _, p, err := net.SplitHostPort(lan); err == nil {
		port = p
	}
	out := []string{}
	for _, ip := range defaultGateways(string(raw)) {
		out = append(out, net.JoinHostPort(ip, port))
	}
	return out
}

// defaultGateways reads the private default gateways from /proc/net/route.
func defaultGateways(table string) []string {
	out := []string{}
	for _, line := range strings.Split(table, "\n") {
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		b, err := hex.DecodeString(f[2])
		if err != nil || len(b) != 4 {
			continue
		}
		// The kernel prints the address in host order (little endian here).
		ip := net.IPv4(b[3], b[2], b[1], b[0])
		if ip.IsPrivate() && !slices.Contains(out, ip.String()) {
			out = append(out, ip.String())
		}
	}
	return out
}

func (l *Link) read(ws *wsConn, heard func()) {
	for {
		data, err := ws.Read(30 * time.Second)
		if err != nil {
			return
		}
		var v any
		if v, err = pyx.Loads(data); err != nil {
			continue
		}
		frame, ok := v.(map[string]any)
		if !ok || frame["t"] != "env" {
			continue
		}
		env, ok := frame["env"].(map[string]any)
		if !ok || env["from"] != l.PhoneID {
			continue
		}
		heard()
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("remote: message from %s failed: %v", l.PhoneID, r)
				}
			}()
			l.OnEnv(env, LAN)
		}()
	}
}

// wsURL: a relay given as http(s):// is dialled as ws(s)://, as aiohttp does.
func wsURL(u string) string {
	switch {
	case strings.HasPrefix(u, "http://"):
		return "ws://" + u[len("http://"):]
	case strings.HasPrefix(u, "https://"):
		return "wss://" + u[len("https://"):]
	}
	return u
}
