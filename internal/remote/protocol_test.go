package remote

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/relay"
)

func ns(ps []map[string]any) []float64 {
	out := []float64{}
	for _, p := range ps {
		out = append(out, pyx.FloatOr(p["body"].(map[string]any)["n"], -1))
	}
	return out
}

func eqF(a []float64, b ...float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func clone(env map[string]any) map[string]any {
	v, _ := pyx.Loads(Dumps(env))
	return v.(map[string]any)
}

func TestProtocol(t *testing.T) {
	desk, phone, stranger := GenerateIdentity(), GenerateIdentity(), GenerateIdentity()

	// identity
	if desk.ID != relay.DeviceID(desk.PK) {
		t.Error("device id differs from the relay's")
	}
	path := filepath.Join(t.TempDir(), "keys", "identity.key")
	a, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := LoadOrCreateIdentity(path)
	if b == nil || a.ID != b.ID {
		t.Error("the key is not loaded after creation")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v", st.Mode().Perm())
	}

	// envelopes
	env, err := Seal(desk, phone.PK, "job.add", map[string]any{"url": "https://x/y.iso"}, 1, false, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(Dumps(env)), "x/y.iso") {
		t.Error("the envelope carries plaintext")
	}
	got, err := OpenEnvelope(phone, desk.PK, env, nil)
	if err != nil || got["type"] != "job.add" || got["body"].(map[string]any)["url"] != "https://x/y.iso" {
		t.Errorf("the peer cannot open it: %v %v", got, err)
	}

	// a plain crypto_box with the X25519 forms, as the Android agent does
	deskCurve, _ := EdToCurve(desk.PK)
	nonceB, _ := UnB64(env["nonce"].(string))
	sealed, _ := UnB64(env["box"].(string))
	var nonce [24]byte
	copy(nonce[:], nonceB)
	plainB, ok := box.Open(nil, sealed, &nonce, &deskCurve, &phone.boxKey)
	var plain map[string]any
	if !ok || json.Unmarshal(plainB, &plain) != nil || plain["body"].(map[string]any)["url"] != "https://x/y.iso" {
		t.Error("not a standard crypto_box of the JSON payload")
	}

	refused := func(name string, mutate func(map[string]any), opener *Identity) {
		bad := clone(env)
		mutate(bad)
		if _, err := OpenEnvelope(opener, desk.PK, bad, nil); err == nil {
			t.Errorf("%s: opened", name)
		} else if _, isP := err.(*ProtocolError); !isP {
			t.Errorf("%s: %T", name, err)
		}
	}
	refused("flipped byte", func(e map[string]any) {
		raw, _ := UnB64(e["box"].(string))
		raw[0] ^= 1
		e["box"] = B64(raw)
	}, phone)
	refused("rewritten seq", func(e map[string]any) { e["seq"] = int64(2) }, phone)
	refused("rewritten id", func(e map[string]any) { e["id"] = "other" }, phone)
	refused("eph switched on", func(e map[string]any) { e["eph"] = true }, phone)
	refused("another device opens it", func(map[string]any) {}, stranger)
	forged, _ := Seal(stranger, phone.PK, "job.add", nil, 1, false, "", nil, false)
	forged["from"] = desk.ID
	if _, err := OpenEnvelope(phone, desk.PK, forged, nil); err == nil {
		t.Error("a stranger posed as the desktop")
	}

	// channel: order, acks, dedupe
	tx, _ := NewChannel(desk, phone.PK)
	rx, _ := NewChannel(phone, desk.PK)
	send := func(kind string, n float64) map[string]any {
		return tx.Send(kind, map[string]any{"n": n}, false, false)
	}
	e1, e2, e3 := send("cmd.pause", 1), send("cmd.pause", 2), send("cmd.pause", 3)
	res := tx.Resend()
	if len(res) != 3 || res[0]["id"] != e1["id"] || res[1]["id"] != e2["id"] || res[2]["id"] != e3["id"] {
		t.Error("unacked messages are not kept for resending in order")
	}
	ready, acks, _ := rx.Receive(e2)
	if len(ready) != 0 || len(acks) != 1 {
		t.Errorf("out of order: ready %v acks %d", ready, len(acks))
	}
	ready, acks, _ = rx.Receive(e1)
	if !eqF(ns(ready), 1, 2) {
		t.Errorf("gap filled: %v", ns(ready))
	}
	if again, _, _ := rx.Receive(e1); len(again) != 0 {
		t.Error("a resend was delivered")
	}
	for _, ack := range acks {
		_, _, _ = tx.Receive(ack)
	}
	_, has1 := tx.unacked[e1["id"].(string)]
	_, has3 := tx.unacked[e3["id"].(string)]
	if has1 || !has3 {
		t.Error("an ack did not clear only the sender's copy")
	}

	tick := tx.Send("job.progress", map[string]any{"done": 5}, true, false)
	ready, acks, _ = rx.Receive(tick)
	_, seqKey := tick["seq"]
	_, kept := tx.unacked[tick["id"].(string)]
	if len(ready) != 1 || pyx.FloatOr(ready[0]["body"].(map[string]any)["done"], 0) != 5 || len(acks) != 0 || seqKey || kept {
		t.Error("ephemeral: not delivered at once without seq, ack or copy")
	}

	e5 := send("cmd.resume", 5)
	_, _, _ = rx.Receive(e5) // seq 4 (e3) missing
	if rx.Stalled() {
		t.Error("a gap is stalled at once")
	}
	rx.gapSince = time.Now().Add(-GapTimeout - time.Second)
	if !rx.Stalled() {
		t.Error("a gap is not stalled after the timeout")
	}
	if r := rx.SkipGap(); !eqF(ns(r), 5) || rx.Stalled() {
		t.Errorf("skipping the gap: %v", ns(r))
	}
	if r, _, _ := rx.Receive(e3); len(r) != 0 {
		t.Error("the late one was delivered")
	}

	// persistence
	roundtrip := func(d map[string]any) map[string]any {
		v, _ := pyx.Loads(Dumps(d))
		return v.(map[string]any)
	}
	tx2, err := ChannelFromDict(desk, roundtrip(tx.ToDict()))
	if err != nil {
		t.Fatal(err)
	}
	sameKeys := len(tx2.unacked) == len(tx.unacked)
	for k := range tx.unacked {
		if _, ok := tx2.unacked[k]; !ok {
			sameKeys = false
		}
	}
	if tx2.OutSeq != tx.OutSeq || !sameKeys {
		t.Error("seq and unacked do not survive a restart")
	}
	nxt := tx2.Send("cmd.pause", map[string]any{"n": 6}, false, false)
	if r, _, _ := rx.Receive(nxt); !eqF(ns(r), 6) {
		t.Errorf("the peer refused what came next: %v", ns(r))
	}
	rx2, _ := ChannelFromDict(phone, roundtrip(rx.ToDict()))
	if r, _, _ := rx2.Receive(nxt); len(r) != 0 {
		t.Error("seen ids do not survive a restart")
	}
}
