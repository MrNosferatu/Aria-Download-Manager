package remote

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/qr"
)

// Join constants.
const (
	JoinTTL  = 300 * time.Second
	JoinPort = 7340
	JoinPath = "/adm/join"
)

var privateNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/29", "192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

func isPrivate(ip net.IP) bool {
	for _, n := range privateNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// LanAddresses: this computer's private IPv4 addresses, the default route's first.
// A variable so a test can name its own network.
var LanAddresses = func() []string {
	var found []string
	has := func(a string) bool {
		for _, f := range found {
			if f == a {
				return true
			}
		}
		return false
	}
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		found = append(found, c.LocalAddr().(*net.UDPAddr).IP.String())
		c.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	out, err := exec.CommandContext(ctx, "ip", "-4", "-j", "addr").Output()
	cancel()
	if err == nil {
		if strings.TrimSpace(string(out)) == "" {
			out = []byte("[]")
		}
		if v, err := pyx.Loads(out); err == nil {
			for _, iface := range pyx.L(v) {
				im := pyx.M(iface)
				name := pyx.StrOr(im["ifname"], "")
				if name == "lo" || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "br-") ||
					strings.HasPrefix(name, "virbr") || strings.HasPrefix(name, "veth") {
					continue
				}
				for _, info := range pyx.L(im["addr_info"]) {
					m := pyx.M(info)
					if local, ok := m["local"].(string); ok && m["family"] == "inet" && !has(local) {
						found = append(found, local)
					}
				}
			}
		}
	}
	var usable []string
	for _, a := range found {
		ip := net.ParseIP(a)
		if ip == nil || ip.To4() == nil {
			continue
		}
		if isPrivate(ip) && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			usable = append(usable, a)
		}
	}
	if len(usable) > 4 {
		usable = usable[:4]
	}
	return usable
}

// JoinDesk shows at most one QR at a time, and what became of it.
type JoinDesk struct {
	e *Engine

	mu       sync.Mutex
	secret   string
	expires  float64
	state    string
	err      string
	device   map[string]any
	link     string
	svg      string
	lan      []string
	viaRelay bool
	server   *http.Server
	hub      *RelayHub
	timer    *time.Timer
}

func newJoinDesk(e *Engine) *JoinDesk { return &JoinDesk{e: e, state: "idle", lan: []string{}} }

func (j *JoinDesk) relay() (string, string) {
	u := strings.TrimSpace(pyx.Str(orAny(j.e.Setting("relay", ""), "")))
	t := strings.TrimSpace(pyx.Str(orAny(j.e.Setting("relay_token", ""), "")))
	if u != "" {
		return u, t
	}
	j.e.mu.Lock()
	defer j.e.mu.Unlock()
	for _, id := range j.e.devOrder {
		if d := j.e.devices[id]; d.Paired && d.Relay != "" {
			return d.Relay, d.Token
		}
	}
	return "", ""
}

// Status of the QR.
func (j *JoinDesk) Status() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status()
}

func (j *JoinDesk) status() map[string]any {
	if j.state == "waiting" && now() > j.expires {
		j.state = "expired"
	}
	var dev any
	if j.device != nil {
		dev = j.device
	}
	lan := make([]any, len(j.lan))
	for i, a := range j.lan {
		lan[i] = a
	}
	out := map[string]any{"state": j.state, "error": j.err, "device": dev, "expires": j.expires,
		"lan": lan, "relay": j.viaRelay}
	if j.state == "waiting" {
		out["link"] = j.link
		out["svg"] = j.svg
	}
	return out
}

func tokenURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func quote(s string) string {
	// urllib.parse.quote(s, safe=""): only A-Za-z0-9_.-~ stay.
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// Start showing a QR.
func (j *JoinDesk) Start() map[string]any {
	j.Stop("cancelled")
	if j.e.Me == nil {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.state, j.err = "failed", "remote downloads are off (remote.enabled)"
		return j.status()
	}
	j.mu.Lock()
	j.secret = tokenURLSafe(16)
	j.expires = now() + JoinTTL.Seconds()
	j.state, j.err, j.device = "waiting", "", nil
	j.lan = []string{}
	j.mu.Unlock()

	if addrs := LanAddresses(); len(addrs) > 0 {
		want := pyx.IntOr(orAny(j.e.Setting("join_port", int64(JoinPort)), int64(JoinPort)), JoinPort)
		if port := j.listen(int(want)); port != 0 {
			j.mu.Lock()
			for _, a := range addrs {
				j.lan = append(j.lan, fmt.Sprintf("%s:%d", a, port))
			}
			j.mu.Unlock()
		}
	}
	u, token := j.relay()
	j.mu.Lock()
	j.viaRelay = u != ""
	j.mu.Unlock()
	if u != "" {
		hub := j.e.Hub(u, token)
		hub.SetStrangers(j.onStranger)
		hub.Start()
		j.mu.Lock()
		j.hub = hub
		j.mu.Unlock()
	}
	j.mu.Lock()
	if len(j.lan) == 0 && !j.viaRelay {
		j.mu.Unlock()
		j.Stop("failed")
		j.mu.Lock()
		defer j.mu.Unlock()
		j.err = "no way in for the phone: no network address here, and no relay set"
		return j.status()
	}
	pk := strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(B64(j.e.Me.PK)), "=")
	parts := []string{"id=" + j.e.Me.ID, "pk=" + pk}
	if len(j.lan) > 0 {
		parts = append(parts, "lan="+quote(strings.Join(j.lan, ",")))
	}
	if u != "" {
		parts = append(parts, "relay="+quote(u))
		if token != "" {
			parts = append(parts, "token="+quote(token))
		}
	}
	parts = append(parts, "secret="+j.secret, "name="+quote(hostname()))
	j.link = "adm-join:1?" + strings.Join(parts, "&")
	j.svg, _ = qr.SVG(j.link, 4)
	wait := time.Duration((j.expires - now()) * float64(time.Second))
	j.timer = time.AfterFunc(max(0, wait), j.expire)
	st := j.status()
	j.mu.Unlock()
	j.e.Poke()
	return st
}

// Stop showing the QR.
func (j *JoinDesk) Stop(state string) {
	j.mu.Lock()
	if j.timer != nil {
		j.timer.Stop()
		j.timer = nil
	}
	if j.state == "waiting" {
		j.state = state
	}
	j.secret = ""
	j.mu.Unlock()
	j.close()
}

func (j *JoinDesk) close() {
	j.mu.Lock()
	srv, hub := j.server, j.hub
	j.server, j.hub = nil, nil
	j.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if hub != nil {
		hub.SetStrangers(nil)
		j.e.DropIdleHubs()
	}
}

func (j *JoinDesk) expire() {
	j.mu.Lock()
	waiting := j.state == "waiting"
	j.mu.Unlock()
	if waiting {
		j.Stop("expired")
		j.e.Poke()
	}
}

func (j *JoinDesk) listen(port int) int {
	mux := http.NewServeMux()
	mux.HandleFunc(JoinPath, j.onPost)
	for _, attempt := range []int{port, 0} {
		ln, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", attempt))
		if err != nil {
			continue
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		j.mu.Lock()
		j.server = srv
		j.mu.Unlock()
		return ln.Addr().(*net.TCPAddr).Port
	}
	return 0
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(Dumps(v))
}

func (j *JoinDesk) onPost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "405: Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16*1024+1))
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "not JSON"})
		return
	}
	if len(raw) > 16*1024 {
		http.Error(w, "413: Request Entity Too Large", http.StatusRequestEntityTooLarge)
		return
	}
	v, err := pyx.Loads(raw)
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "not JSON"})
		return
	}
	body, ok := v.(map[string]any)
	if !ok {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "not an object"})
		return
	}
	if msg := j.take(pyx.Str(orNil(body["secret"], "")), pyx.Str(orNil(body["link"], ""))); msg != "" {
		writeJSON(w, 403, map[string]any{"ok": false, "error": msg})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "name": hostname()})
}

func (j *JoinDesk) onStranger(env map[string]any) {
	pk := SenderPK(env)
	if pk == nil {
		return
	}
	ch, err := NewChannel(j.e.Me, pk)
	if err != nil {
		return
	}
	ready, acks, err := ch.Receive(env)
	if err != nil {
		return
	}
	j.mu.Lock()
	hub := j.hub
	j.mu.Unlock()
	for _, ack := range acks {
		if hub != nil {
			hub.Send(envFrame(ack))
		}
	}
	for _, p := range ready {
		if p["type"] != "pair.offer" {
			continue
		}
		body := pyx.M(p["body"])
		link := pyx.Str(orNil(body["link"], ""))
		info, err := ParsePairLink(link)
		if err != nil || string(info.PK) != string(pk) {
			continue
		}
		j.take(pyx.Str(orNil(body["secret"], "")), link)
	}
}

func (j *JoinDesk) take(secret, link string) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state != "waiting" || j.secret == "" {
		return "no QR code is shown on this computer"
	}
	if now() > j.expires {
		return "the QR code expired"
	}
	if !hmac.Equal([]byte(secret), []byte(j.secret)) {
		return "wrong secret"
	}
	j.secret = ""
	j.state = "pairing"
	go j.pair(link)
	return ""
}

func (j *JoinDesk) pair(link string) {
	dev, err := j.e.Pair(link)
	j.mu.Lock()
	if err != nil {
		j.state = "failed"
		j.err = err.Error()
	} else {
		j.device = dev
		j.state = "paired"
	}
	if j.timer != nil {
		j.timer.Stop()
		j.timer = nil
	}
	j.mu.Unlock()
	j.close()
	j.e.Poke()
}
