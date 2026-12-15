// Package remote is the phone link: envelopes and keys (docs/protocol/
// remote-agent.md §2, §3), the LAN/relay links, pairing from a QR code, and
// the phone as a download engine.
package remote

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"filippo.io/edwards25519"
	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/nacl/box"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Protocol constants.
const (
	Version    = 1
	SeenLimit  = 4096
	GapTimeout = 30 * time.Second
)

// ProtocolError is an envelope that cannot be trusted or read.
type ProtocolError struct{ Msg string }

func (e *ProtocolError) Error() string { return e.Msg }

func perr(format string, a ...any) error { return &ProtocolError{fmt.Sprintf(format, a...)} }

// B64 is standard base64.
func B64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// UnB64 decodes standard base64 (padding optional, like Python's lenient
// decoder for the cases the protocol uses).
func UnB64(text string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(text); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(text)
}

// DeviceID is base32(blake2b(pk, 10 bytes)), lowercase, no padding.
func DeviceID(pk []byte) string {
	h, _ := blake2b.New(10, nil)
	h.Write(pk)
	return string(bytes.ToLower([]byte(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(h.Sum(nil)))))
}

// Identity is this device's Ed25519 key and its X25519 form.
type Identity struct {
	priv   ed25519.PrivateKey
	PK     []byte
	ID     string
	boxKey [32]byte
}

// NewIdentity from a 32-byte seed.
func NewIdentity(seed []byte) *Identity {
	priv := ed25519.NewKeyFromSeed(seed)
	pk := []byte(priv.Public().(ed25519.PublicKey))
	h := sha512.Sum512(seed)
	h[0] &= 248
	h[31] &= 127
	h[31] |= 64
	id := &Identity{priv: priv, PK: pk, ID: DeviceID(pk)}
	copy(id.boxKey[:], h[:32])
	return id
}

// GenerateIdentity makes a new key.
func GenerateIdentity() *Identity {
	seed := make([]byte, 32)
	_, _ = rand.Read(seed)
	return NewIdentity(seed)
}

// LoadOrCreateIdentity: a 0600 file of 32 raw seed bytes.
func LoadOrCreateIdentity(path string) (*Identity, error) {
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		seed, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if len(seed) != 32 {
			return nil, perr("%s: not a 32-byte key", path)
		}
		return NewIdentity(seed), nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	seed := make([]byte, 32)
	_, _ = rand.Read(seed)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	_, werr := f.Write(seed)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, werr
	}
	return NewIdentity(seed), nil
}

// Sign data.
func (id *Identity) Sign(data []byte) []byte { return ed25519.Sign(id.priv, data) }

// Box is a precomputed crypto_box key with one peer.
type Box struct{ shared [32]byte }

// EdToCurve converts an Ed25519 public key to X25519, as libsodium does.
func EdToCurve(pk []byte) ([32]byte, error) {
	var out [32]byte
	if len(pk) != 32 {
		return out, errors.New("bad public key length")
	}
	p, err := new(edwards25519.Point).SetBytes(pk)
	if err != nil {
		return out, errors.New("invalid public key")
	}
	if new(edwards25519.Point).MultByCofactor(p).Equal(edwards25519.NewIdentityPoint()) == 1 {
		return out, errors.New("public key of small order")
	}
	copy(out[:], p.BytesMontgomery())
	return out, nil
}

// BoxFor the peer's Ed25519 key.
func (id *Identity) BoxFor(peerPK []byte) (*Box, error) {
	curve, err := EdToCurve(peerPK)
	if err != nil {
		return nil, err
	}
	b := &Box{}
	box.Precompute(&b.shared, &curve, &id.boxKey)
	return b, nil
}

// Encrypt with a 24-byte nonce: MAC || ciphertext (crypto_box_easy).
func (b *Box) Encrypt(msg []byte, nonce *[24]byte) []byte {
	return box.SealAfterPrecomputation(nil, msg, nonce, &b.shared)
}

// Decrypt the reverse.
func (b *Box) Decrypt(sealed []byte, nonce []byte) ([]byte, error) {
	if len(nonce) != 24 {
		return nil, errors.New("The nonce must be exactly 24 bytes long")
	}
	var n [24]byte
	copy(n[:], nonce)
	out, ok := box.OpenAfterPrecomputation(nil, sealed, &n, &b.shared)
	if !ok {
		return nil, errors.New("An error occurred trying to decrypt the message")
	}
	return out, nil
}

// UUID4 is a random UUID string.
func UUID4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Dumps is compact JSON without HTML escaping.
func Dumps(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// Seal encrypts a payload into an envelope for peerPK. seq < 0 means none.
func Seal(me *Identity, peerPK []byte, kind string, body map[string]any, seq int64, eph bool, msgID string, bx *Box, withPK bool) (map[string]any, error) {
	if msgID == "" {
		msgID = UUID4()
	}
	to := DeviceID(peerPK)
	var seqV any
	if seq >= 0 {
		seqV = seq
	}
	if body == nil {
		body = map[string]any{}
	}
	payload := map[string]any{"type": kind, "ts": time.Now().UnixMilli(), "body": body,
		"id": msgID, "seq": seqV, "eph": eph, "from": me.ID, "to": to}
	if bx == nil {
		var err error
		if bx, err = me.BoxFor(peerPK); err != nil {
			return nil, err
		}
	}
	var nonce [24]byte
	_, _ = rand.Read(nonce[:])
	sealed := bx.Encrypt(Dumps(payload), &nonce)
	env := map[string]any{"v": int64(Version), "from": me.ID, "to": to, "id": msgID, "eph": eph,
		"nonce": B64(nonce[:]), "box": B64(sealed)}
	if seq >= 0 {
		env["seq"] = seq
	}
	if withPK {
		env["pk"] = B64(me.PK)
	}
	return env, nil
}

// SenderPK is the sender's key in a pairing envelope, if it matches "from".
func SenderPK(env map[string]any) []byte {
	s, ok := env["pk"].(string)
	if !ok {
		return nil
	}
	pk, err := UnB64(s)
	if err != nil || len(pk) != 32 || !pyEq(DeviceID(pk), env["from"]) {
		return nil
	}
	return pk
}

// pyEq is Python's == for JSON values (1 == 1.0).
func pyEq(a, b any) bool {
	fa, aNum := num(a)
	fb, bNum := num(b)
	if aNum && bNum {
		return fa == fb
	}
	return reflect.DeepEqual(a, b)
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// OpenEnvelope decrypts and checks an envelope from peerPK.
func OpenEnvelope(me *Identity, peerPK []byte, env map[string]any, bx *Box) (map[string]any, error) {
	if env == nil || !pyEq(env["v"], int64(Version)) {
		return nil, perr("unsupported envelope version")
	}
	if !pyEq(env["to"], me.ID) || !pyEq(env["from"], DeviceID(peerPK)) {
		return nil, perr("envelope is not between these devices")
	}
	if bx == nil {
		var err error
		if bx, err = me.BoxFor(peerPK); err != nil {
			return nil, perr("cannot open envelope: %v", err)
		}
	}
	boxS, ok1 := env["box"].(string)
	nonceS, ok2 := env["nonce"].(string)
	if !ok1 || !ok2 {
		return nil, perr("cannot open envelope: missing box or nonce")
	}
	sealed, err := UnB64(boxS)
	if err != nil {
		return nil, perr("cannot open envelope: %v", err)
	}
	nonce, err := UnB64(nonceS)
	if err != nil {
		return nil, perr("cannot open envelope: %v", err)
	}
	plain, err := bx.Decrypt(sealed, nonce)
	if err != nil {
		return nil, perr("cannot open envelope: %v", err)
	}
	v, err := pyx.Loads(plain)
	if err != nil {
		return nil, perr("cannot open envelope: %v", err)
	}
	payload, ok := v.(map[string]any)
	if !ok {
		return nil, perr("cannot open envelope: not an object")
	}
	for _, key := range []string{"id", "from", "to"} {
		if !pyEq(payload[key], env[key]) {
			return nil, perr("envelope %s was altered", key)
		}
	}
	if !pyEq(payload["seq"], env["seq"]) || pyx.Truthy(payload["eph"]) != pyx.Truthy(env["eph"]) {
		return nil, perr("envelope seq/eph was altered")
	}
	if _, ok := payload["type"].(string); !ok {
		return nil, perr("malformed payload")
	}
	if _, ok := payload["body"].(map[string]any); !ok {
		return nil, perr("malformed payload")
	}
	return payload, nil
}

type held struct {
	env, payload map[string]any
}

// Channel is ordering, acks and dedupe with one peer (§3). Not safe for
// concurrent use: the engine serializes it.
type Channel struct {
	me       *Identity
	PeerPK   []byte
	PeerID   string
	box      *Box
	OutSeq   int64
	InSeq    int64
	unacked  map[string]map[string]any
	ackOrder []string
	held     map[int64]held
	gapSince time.Time
	seen     []string
	seenSet  map[string]bool
}

// NewChannel with a peer.
func NewChannel(me *Identity, peerPK []byte) (*Channel, error) {
	bx, err := me.BoxFor(peerPK)
	if err != nil {
		return nil, err
	}
	return &Channel{me: me, PeerPK: peerPK, PeerID: DeviceID(peerPK), box: bx,
		unacked: map[string]map[string]any{}, held: map[int64]held{}, seenSet: map[string]bool{}}, nil
}

// Send makes an envelope; non-ephemeral ones are kept until acked.
func (c *Channel) Send(kind string, body map[string]any, eph, withPK bool) map[string]any {
	seq := int64(-1)
	if !eph {
		c.OutSeq++
		seq = c.OutSeq
	}
	env, err := Seal(c.me, c.PeerPK, kind, body, seq, eph, "", c.box, withPK)
	if err != nil {
		return nil
	}
	if !eph {
		id := env["id"].(string)
		if _, ok := c.unacked[id]; !ok {
			c.ackOrder = append(c.ackOrder, id)
		}
		c.unacked[id] = env
	}
	return env
}

func (c *Channel) unackedList() []map[string]any {
	out := make([]map[string]any, 0, len(c.unacked))
	kept := c.ackOrder[:0]
	for _, id := range c.ackOrder {
		if e, ok := c.unacked[id]; ok {
			out = append(out, e)
			kept = append(kept, id)
		}
	}
	c.ackOrder = kept
	return out
}

// Resend is everything not yet acked, oldest first.
func (c *Channel) Resend() []map[string]any {
	out := c.unackedList()
	sort.SliceStable(out, func(i, j int) bool {
		return pyx.FloatOr(out[i]["seq"], 0) < pyx.FloatOr(out[j]["seq"], 0)
	})
	return out
}

func seqOf(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// Receive takes one envelope off the wire: payloads to act on, in order,
// and envelopes to send back (acks).
func (c *Channel) Receive(env map[string]any) ([]map[string]any, []map[string]any, error) {
	payload, err := OpenEnvelope(c.me, c.PeerPK, env, c.box)
	if err != nil {
		return nil, nil, err
	}
	if payload["type"] == "ack" {
		id := pyx.Str(payload["body"].(map[string]any)["id"])
		if payload["body"].(map[string]any)["id"] == nil {
			id = "None"
		}
		delete(c.unacked, id)
		return nil, nil, nil
	}
	if pyx.Truthy(payload["eph"]) {
		return []map[string]any{payload}, nil, nil
	}
	envID, ok := env["id"]
	if !ok {
		return nil, nil, perr("envelope has no id")
	}
	ack := c.Send("ack", map[string]any{"id": envID}, true, false)
	idKey := pyx.Str(envID)
	seq, isInt := seqOf(payload["seq"])
	if c.seenSet[idKey] || !isInt || seq <= c.InSeq {
		return nil, []map[string]any{ack}, nil
	}
	c.remember(idKey)
	if seq != c.InSeq+1 {
		c.held[seq] = held{env, payload}
		if c.gapSince.IsZero() {
			c.gapSince = time.Now()
		}
		return nil, []map[string]any{ack}, nil
	}
	ready := []map[string]any{payload}
	c.InSeq = seq
	for {
		h, ok := c.held[c.InSeq+1]
		if !ok {
			break
		}
		c.InSeq++
		delete(c.held, c.InSeq)
		ready = append(ready, h.payload)
	}
	if len(c.held) > 0 {
		c.gapSince = time.Now()
	} else {
		c.gapSince = time.Time{}
	}
	return ready, []map[string]any{ack}, nil
}

// Stalled: a gap has waited past GapTimeout.
func (c *Channel) Stalled() bool {
	return !c.gapSince.IsZero() && time.Since(c.gapSince) > GapTimeout
}

// SkipGap gives up on the gap and delivers what was held.
func (c *Channel) SkipGap() []map[string]any {
	seqs := make([]int64, 0, len(c.held))
	for s := range c.held {
		seqs = append(seqs, s)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	var ready []map[string]any
	for _, s := range seqs {
		ready = append(ready, c.held[s].payload)
	}
	if len(seqs) > 0 {
		c.InSeq = seqs[len(seqs)-1]
	}
	c.held = map[int64]held{}
	c.gapSince = time.Time{}
	return ready
}

func (c *Channel) remember(id string) {
	if len(c.seen) == SeenLimit {
		delete(c.seenSet, c.seen[0])
		c.seen = c.seen[1:]
	}
	c.seen = append(c.seen, id)
	c.seenSet[id] = true
}

// ToDict is the channel's persistent state.
func (c *Channel) ToDict() map[string]any {
	unacked := []any{}
	for _, e := range c.unackedList() {
		unacked = append(unacked, e)
	}
	seen := make([]any, 0, len(c.seen))
	for _, s := range c.seen {
		seen = append(seen, s)
	}
	return map[string]any{"peer_pk": B64(c.PeerPK), "out_seq": c.OutSeq, "in_seq": c.InSeq,
		"unacked": unacked, "seen": seen}
}

// ChannelFromDict restores ToDict's state.
func ChannelFromDict(me *Identity, data map[string]any) (*Channel, error) {
	s, ok := data["peer_pk"].(string)
	if !ok {
		return nil, errors.New("peer_pk")
	}
	pk, err := UnB64(s)
	if err != nil {
		return nil, err
	}
	c, err := NewChannel(me, pk)
	if err != nil {
		return nil, err
	}
	for _, f := range []struct {
		key string
		dst *int64
	}{{"out_seq", &c.OutSeq}, {"in_seq", &c.InSeq}} {
		v, present := data[f.key]
		if !present {
			continue
		}
		n, ok := pyx.Int(v)
		if !ok {
			return nil, errors.New(f.key)
		}
		*f.dst = n
	}
	for _, e := range pyx.L(data["unacked"]) {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, errors.New("unacked")
		}
		id := pyx.Str(m["id"])
		if _, dup := c.unacked[id]; !dup {
			c.ackOrder = append(c.ackOrder, id)
		}
		c.unacked[id] = m
	}
	for _, id := range pyx.L(data["seen"]) {
		c.remember(pyx.Str(id))
	}
	return c, nil
}
