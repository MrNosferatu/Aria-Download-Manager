package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type device struct {
	t    *testing.T
	url  string
	priv ed25519.PrivateKey
	id   string
	ws   *websocket.Conn
}

func newDevice(t *testing.T, url string, priv ed25519.PrivateKey) *device {
	if priv == nil {
		_, priv, _ = ed25519.GenerateKey(rand.Reader)
	}
	return &device{t: t, url: url, priv: priv, id: DeviceID(priv.Public().(ed25519.PublicKey))}
}

func (d *device) connect(token string, signWith ed25519.PrivateKey) map[string]any {
	ws, _, err := websocket.DefaultDialer.Dial(d.url, nil)
	if err != nil {
		d.t.Fatal(err)
	}
	d.ws = ws
	ch := d.recv(5 * time.Second)
	nonce, _ := base64.StdEncoding.DecodeString(ch["nonce"].(string))
	if signWith == nil {
		signWith = d.priv
	}
	_ = ws.WriteJSON(map[string]any{"t": "auth", "token": token,
		"pk":  base64.StdEncoding.EncodeToString(d.priv.Public().(ed25519.PublicKey)),
		"sig": base64.StdEncoding.EncodeToString(ed25519.Sign(signWith, nonce))})
	return d.recv(5 * time.Second)
}

func (d *device) send(to string, eph bool, sender string) string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	id := hex.EncodeToString(raw)
	if sender == "" {
		sender = d.id
	}
	_ = d.ws.WriteJSON(map[string]any{"t": "env", "env": map[string]any{
		"v": 1, "from": sender, "to": to, "id": id, "seq": 1, "eph": eph, "nonce": "n", "box": "x"}})
	return id
}

func (d *device) recv(timeout time.Duration) map[string]any {
	_ = d.ws.SetReadDeadline(time.Now().Add(timeout))
	kind, data, err := d.ws.ReadMessage()
	if err != nil || kind != websocket.TextMessage {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	return m
}

func (d *device) recvAll() []map[string]any {
	var out []map[string]any
	for f := d.recv(500 * time.Millisecond); f != nil; f = d.recv(500 * time.Millisecond) {
		out = append(out, f)
	}
	return out
}

func (d *device) close() {
	if d.ws != nil {
		_ = d.ws.Close()
	}
}

func envIDs(frames []map[string]any) []string {
	out := []string{}
	for _, f := range frames {
		if f["t"] == "env" {
			out = append(out, f["env"].(map[string]any)["id"].(string))
		}
	}
	return out
}

func serve(t *testing.T, db string, s Settings) (string, func()) {
	mb, err := OpenMailbox(db)
	if err != nil {
		t.Fatal(err)
	}
	r := New(mb, s)
	srv := httptest.NewServer(r.Handler())
	return "ws" + strings.TrimPrefix(srv.URL, "http") + Path, func() { r.Shutdown(); srv.Close() }
}

func TestRelay(t *testing.T) {
	check := func(name string, ok bool, detail ...any) {
		if !ok {
			t.Errorf("%s %v", name, detail)
		}
	}
	id := DeviceID([]byte(strings.Repeat("k", 32)))
	check("device id is 16 lowercase base32 chars", len(id) == 16 && id == strings.ToLower(id))

	db := filepath.Join(t.TempDir(), "mail.db")
	def := DefaultSettings()
	capped := def
	capped.MaxMessages = 3
	url, stop := serve(t, db, capped)

	phone, desk := newDevice(t, url, nil), newDevice(t, url, nil)
	ok := phone.connect("", nil)
	check("a signed challenge is accepted and names the device",
		reflect.DeepEqual(ok, map[string]any{"t": "ok", "id": phone.id}), ok)
	bad := newDevice(t, url, nil)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	denied := bad.connect("", other)
	check("a signature from another key is refused", denied["t"] == "denied", denied)
	bad.close()

	// live routing
	desk.connect("", nil)
	sent := desk.send(phone.id, false, "")
	got := phone.recv(time.Second)
	check("an envelope reaches an online device as sent", got != nil &&
		got["env"].(map[string]any)["id"] == sent && got["env"].(map[string]any)["from"] == desk.id, got)
	desk.send(phone.id, false, phone.id)
	e := desk.recv(time.Second)
	check("an envelope claiming another sender is refused",
		e != nil && e["t"] == "error" && strings.Contains(e["message"].(string), "from"), e)
	check("and never delivered", phone.recv(300*time.Millisecond) == nil)

	// presence
	_ = desk.ws.WriteJSON(map[string]any{"t": "watch", "ids": []string{phone.id}})
	p := desk.recv(time.Second)
	check("watch answers with presence now", reflect.DeepEqual(p, map[string]any{"t": "presence", "id": phone.id, "online": true}), p)
	phone.close()
	p = desk.recv(time.Second)
	check("and on change", reflect.DeepEqual(p, map[string]any{"t": "presence", "id": phone.id, "online": false}), p)

	// mailbox
	stored := []string{desk.send(phone.id, false, ""), desk.send(phone.id, false, "")}
	desk.send(phone.id, true, "")
	desk.send(phone.id, false, "") // third stored: at the cap of 3
	over := desk.send(phone.id, false, "")
	full := desk.recv(time.Second)
	check("a full mailbox tells the sender", full != nil && full["t"] == "full" && full["id"] == over, full)

	phone = newDevice(t, url, phone.priv)
	phone.connect("", nil)
	frames := phone.recvAll()
	ids := envIDs(frames)
	check("stored mail is delivered on connect, in order",
		len(ids) == 3 && reflect.DeepEqual(ids[:2], stored), ids)
	noEph := true
	for _, f := range frames {
		if f["t"] == "env" && f["env"].(map[string]any)["eph"] == true {
			noEph = false
		}
	}
	check("progress ticks for an offline device were dropped", noEph)
	pr := desk.recv(time.Second)
	check("the watcher sees it come back", pr != nil && pr["online"] == true, pr)

	phone.close()
	phone = newDevice(t, url, phone.priv)
	phone.connect("", nil)
	check("undeleted mail is delivered again", len(envIDs(phone.recvAll())) == 3)
	_ = phone.ws.WriteJSON(map[string]any{"t": "del", "ids": ids})
	time.Sleep(200 * time.Millisecond)
	phone.close()
	phone = newDevice(t, url, phone.priv)
	phone.connect("", nil)
	check("deleted mail is gone", len(envIDs(phone.recvAll())) == 0)

	// a second connection of the same device replaces the first
	again := newDevice(t, url, phone.priv)
	again.connect("", nil)
	time.Sleep(200 * time.Millisecond)
	check("the older connection is closed", phone.recv(500*time.Millisecond) == nil)
	sent = desk.send(phone.id, false, "")
	got = again.recv(time.Second)
	check("and mail goes to the newer one", got != nil && got["env"].(map[string]any)["id"] == sent, got)
	again.close()
	desk.close()
	stop()

	// survives a restart; expiry
	url, stop = serve(t, db, def)
	a, b := newDevice(t, url, nil), newDevice(t, url, nil)
	a.connect("", nil)
	kept := a.send(b.id, false, "")
	time.Sleep(100 * time.Millisecond)
	a.close()
	stop()
	url, stop = serve(t, db, def)
	b2 := newDevice(t, url, b.priv)
	b2.connect("", nil)
	check("mail survives a relay restart", reflect.DeepEqual(envIDs(b2.recvAll()), []string{kept}))
	b2.close()
	stop()

	mb, err := OpenMailbox(db)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = mb.db.Exec("UPDATE mail SET created = ?", unix()-8*86400)
	check("mail older than the TTL expires", mb.Expire(7*24*time.Hour) >= 1 && len(mb.Waiting(b.id)) == 0)
	mb.Close()

	// shared token
	withTok := def
	withTok.Token = "s3cret"
	url, stop = serve(t, ":memory:", withTok)
	defer stop()
	d := newDevice(t, url, nil)
	check("with a token set, a client without it is refused", d.connect("", nil)["t"] == "denied")
	d.close()
	d = newDevice(t, url, nil)
	check("and one with it is let in", d.connect("s3cret", nil)["t"] == "ok")
	d.close()
}
