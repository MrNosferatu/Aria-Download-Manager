// Package qbt runs qBittorrent as the torrent engine, next to aria2c for
// everything else: real per-file priorities, sequential download and a
// current BitTorrent stack. To the UIs a qBittorrent torrent is one more row
// in the snapshot, with a gid of qb-<infohash> and engine "qbittorrent".
//
// Talks to qBittorrent's Web API v2, 4.x (pause/resume) and 5.x (stop/start).
package qbt

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/history"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/limits"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Engine name and gid prefix.
const (
	EngineName = "qbittorrent"
	Prefix     = "qb-"
	// ETAInfinite is qBittorrent's eta for "never".
	ETAInfinite = 8640000
	// UploadFloor: upload cap of a download-only torrent (qBittorrent reads 0 as unlimited).
	UploadFloor = 1024
	// Sequential and FirstLast are pseudo-options the UIs read and write.
	Sequential = "sequential-download"
	FirstLast  = "first-last-piece-first"
)

// PieceOrderFlags: sequential and first-and-last for a new torrent. The add
// form's piece order (torrent-piece-order) or its two switches win over the
// Settings default.
func PieceOrderFlags(options map[string]any, def string) (seq, firstLast bool) {
	order := def
	if v := pyx.Str(options[config.PieceOrderKey]); options[config.PieceOrderKey] != nil && v != "" {
		order = v
	}
	seq, firstLast = order == config.PieceInOrder, order == config.PieceFirstLast
	if v, has := options[Sequential]; has && v != nil {
		seq = limits.Truthy(v)
	}
	if v, has := options[FirstLast]; has && v != nil {
		firstLast = limits.Truthy(v)
	}
	return seq, firstLast
}

// QBOnlyOptions are add options only qBittorrent reads; aria2c would refuse
// them.
var QBOnlyOptions = []string{Sequential, FirstLast, config.PieceOrderKey}

// LevelToQB maps the UIs' four levels to qBittorrent's numbers.
var LevelToQB = map[int64]int64{0: 0, 1: 1, 2: 6, 3: 7}

// QueueOption is one of qBittorrent's queue limits.
type QueueOption struct{ Key, Name, Pref string }

// QueueOptions: UI key, key under "torrent:", qBittorrent preference.
var QueueOptions = []QueueOption{
	{"torrent-max-active-downloads", "max_active_downloads", "max_active_downloads"},
	{"torrent-max-active-seeding", "max_active_seeding", "max_active_uploads"},
	{"torrent-max-active", "max_active", "max_active_torrents"},
}

func set(items ...string) map[string]bool {
	m := map[string]bool{}
	for _, i := range items {
		m[i] = true
	}
	return m
}

// qBittorrent states.
var (
	Seeding   = set("uploading", "stalledUP", "forcedUP")
	Queued    = set("queuedDL", "queuedUP")
	StoppedDL = set("pausedDL", "stoppedDL")
	StoppedUP = set("pausedUP", "stoppedUP")
	Failed    = set("error", "missingFiles")
	Metadata  = set("metaDL", "forcedMetaDL")
)

// Error is a qBittorrent failure with the HTTP status it maps to.
type Error struct {
	Message string
	Status  int
}

func (e *Error) Error() string { return e.Message }

// IsGID: is this a qBittorrent gid?
func IsGID(gid string) bool { return strings.HasPrefix(gid, Prefix) }

// GIDFor an info hash.
func GIDFor(h string) string { return Prefix + strings.ToLower(h) }

// HashOf a gid.
func HashOf(gid string) string { return strings.ToLower(strings.TrimPrefix(gid, Prefix)) }

// ToQBPriority maps a level.
func ToQBPriority(level int64) int64 {
	if p, ok := LevelToQB[level]; ok {
		return p
	}
	return 1
}

// FromQBPriority maps back.
func FromQBPriority(prio int64) int64 {
	switch {
	case prio <= 0:
		return 0
	case prio >= 7:
		return 3
	case prio >= 6:
		return 2
	}
	return 1
}

// IsMagnet link.
func IsMagnet(uri string) bool { return strings.HasPrefix(strings.ToLower(uri), "magnet:") }

// IsTorrentURL: an http(s) link to a .torrent.
func IsTorrentURL(uri string) bool {
	u, err := url.Parse(uri)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && strings.HasSuffix(strings.ToLower(u.Path), ".torrent")
}

var reHex40 = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// MagnetHash is the info hash qBittorrent keys a magnet by, or "".
func MagnetHash(uri string) string {
	q := ""
	if i := strings.Index(uri, "?"); i >= 0 {
		q = uri[i+1:]
	}
	if i := strings.Index(q, "#"); i >= 0 {
		q = q[:i]
	}
	values, err := url.ParseQuery(q)
	if err != nil && values == nil {
		return ""
	}
	v2 := ""
	for _, xt := range values["xt"] {
		lower := strings.ToLower(xt)
		if strings.HasPrefix(lower, "urn:btih:") {
			value := xt[9:]
			if len(value) == 40 && reHex40.MatchString(value) {
				return strings.ToLower(value)
			}
			if len(value) == 32 {
				if raw, err := base32.StdEncoding.DecodeString(strings.ToUpper(value)); err == nil {
					return hex.EncodeToString(raw)
				}
			}
		} else if strings.HasPrefix(lower, "urn:btmh:1220") && len(xt) >= 13+64 {
			// A v2 multihash (sha2-256); qBittorrent shows its first 40 digits.
			v2 = strings.ToLower(xt[13 : 13+40])
		}
	}
	return v2
}

// bend is the index just past the bencoded value at i.
func bend(data []byte, i int) (int, error) {
	if i >= len(data) {
		return 0, errors.New("truncated")
	}
	c := data[i]
	switch {
	case c == 'i':
		j := bytes.IndexByte(data[i:], 'e')
		if j < 0 {
			return 0, errors.New("truncated")
		}
		return i + j + 1, nil
	case c == 'l' || c == 'd':
		i++
		for {
			if i >= len(data) {
				return 0, errors.New("truncated")
			}
			if data[i] == 'e' {
				return i + 1, nil
			}
			var err error
			if i, err = bend(data, i); err != nil {
				return 0, err
			}
		}
	case c >= '0' && c <= '9':
		j := bytes.IndexByte(data[i:], ':')
		if j < 0 {
			return 0, errors.New("truncated")
		}
		n, err := strconv.Atoi(string(data[i : i+j]))
		if err != nil {
			return 0, err
		}
		end := i + j + 1 + n
		if end > len(data) {
			return 0, errors.New("truncated")
		}
		return end, nil
	}
	return 0, fmt.Errorf("bad bencode at %d", i)
}

type item struct {
	key        string
	start, end int
}

// dictItems lists a bencoded dict's entries, lazily like a generator:
// stop (returning true) and what follows is never read.
func dictItems(data []byte, stop func(item) bool) ([]item, error) {
	if len(data) == 0 || data[0] != 'd' {
		return nil, errors.New("not a dictionary")
	}
	var out []item
	i := 1
	for {
		if i >= len(data) {
			return nil, errors.New("truncated")
		}
		if data[i] == 'e' {
			return out, nil
		}
		j := bytes.IndexByte(data[i:], ':')
		if j < 0 {
			return nil, errors.New("truncated")
		}
		size, err := strconv.Atoi(string(data[i : i+j]))
		if err != nil || i+j+1+size > len(data) {
			return nil, errors.New("bad key")
		}
		key := string(data[i+j+1 : i+j+1+size])
		i = i + j + 1 + size
		end, err := bend(data, i)
		if err != nil {
			return nil, err
		}
		out = append(out, item{key, i, end})
		if stop != nil && stop(out[len(out)-1]) {
			return out, nil
		}
		i = end
	}
}

// TorrentHash is a .torrent's info hash the way qBittorrent reports it.
func TorrentHash(data []byte) (string, error) {
	items, err := dictItems(data, func(it item) bool { return it.key == "info" })
	if err != nil {
		return "", err
	}
	for _, it := range items {
		if it.key != "info" {
			continue
		}
		info := data[it.start:it.end]
		keys, err := dictItems(info, nil)
		if err != nil {
			return "", err
		}
		for _, k := range keys {
			if k.key == "pieces" {
				sum := sha1.Sum(info)
				return hex.EncodeToString(sum[:]), nil
			}
		}
		sum := sha256.Sum256(info)
		return hex.EncodeToString(sum[:])[:40], nil
	}
	return "", errors.New("no info dictionary")
}

// LooksLikeTorrent data.
func LooksLikeTorrent(data []byte) bool { _, err := TorrentHash(data); return err == nil }

// ParseSpeed: aria2-style speed ("500K", "2M") to bytes per second.
func ParseSpeed(v any) int64 { return config.ParseSpeed(v) }

// Bucketize piece states (0 missing, 1 downloading, 2 done) to 0-100 per bucket.
func Bucketize(states []any, buckets int) []int64 {
	if len(states) == 0 {
		return []int64{}
	}
	values := make([]float64, len(states))
	for i, s := range states {
		switch pyx.IntOr(s, 0) {
		case 2:
			values[i] = 100
		case 1:
			values[i] = 50
		}
	}
	if buckets > len(values) {
		buckets = len(values)
	}
	if buckets < 1 {
		buckets = 1
	}
	size := float64(len(values)) / float64(buckets)
	out := make([]int64, buckets)
	for i := 0; i < buckets; i++ {
		start := int(float64(i) * size)
		end := int(float64(i+1) * size)
		if end < start+1 {
			end = start + 1
		}
		if end > len(values) {
			end = len(values)
		}
		sum := 0.0
		for _, v := range values[start:end] {
			sum += v
		}
		out[i] = pyx.RoundInt(sum / float64(end-start))
	}
	return out
}

func stamp(v any) any {
	n, ok := pyx.Int(v)
	if !ok {
		if v == nil {
			return nil
		}
		return nil
	}
	if n > 0 && float64(n) < float64(time.Now().Unix())+86400 {
		return n
	}
	return nil
}

// StatusOf a qBittorrent state.
func StatusOf(state string) string {
	switch {
	case StoppedUP[state]:
		return "complete"
	case StoppedDL[state]:
		return "paused"
	case Queued[state]:
		return "waiting"
	case Failed[state]:
		return "error"
	}
	return "active"
}

// EnsureINI sets keys in a QSettings ini file, keeping everything else.
func EnsureINI(path string, sections []string, values map[string][][2]string) error {
	var lines []string
	if raw, err := os.ReadFile(path); err == nil {
		lines = strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
	}
	pending := map[string][][2]string{}
	for k, v := range values {
		pending[k] = append([][2]string{}, v...)
	}
	var out []string
	section := ""
	hasSection := false
	flush := func(name string) {
		for _, kv := range pending[name] {
			out = append(out, kv[0]+"="+kv[1])
		}
		delete(pending, name)
	}
	take := func(sec, key string) (string, bool) {
		for i, kv := range pending[sec] {
			if kv[0] == key {
				pending[sec] = append(pending[sec][:i:i], pending[sec][i+1:]...)
				return kv[1], true
			}
		}
		return "", false
	}
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			if hasSection {
				flush(section)
			}
			section, hasSection = s[1:len(s)-1], true
			out = append(out, line)
			continue
		}
		if _, ok := pending[section]; ok && hasSection && strings.Contains(line, "=") {
			key := strings.TrimSpace(strings.SplitN(line, "=", 2)[0])
			if v, ok := take(section, key); ok {
				out = append(out, key+"="+v)
				continue
			}
		}
		out = append(out, line)
	}
	if hasSection {
		flush(section)
	}
	for _, name := range sections {
		if _, ok := pending[name]; ok {
			out = append(out, "["+name+"]")
			flush(name)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(out, "\n")+"\n"), 0o644)
}

// ---- Web API client -------------------------------------------------------

// Client is the Web API v2 client.
type Client struct {
	Host, Username, Password string
	Port                     int
	http                     *http.Client

	mu          sync.Mutex
	legacyVerbs *bool
}

// NewClient makes a client.
func NewClient(host string, port int, username, password string) *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{Host: host, Port: port, Username: username, Password: password,
		http: &http.Client{Timeout: 20 * time.Second, Jar: jar, Transport: &http.Transport{Proxy: nil}}}
}

// URL of the Web UI.
func (c *Client) URL() string {
	host := c.Host
	if host == "0.0.0.0" || host == "::" || host == "" {
		host = "127.0.0.1"
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("http://%s:%d", host, c.Port)
}

// Close drops idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

type body struct {
	form        url.Values
	raw         []byte
	contentType string
}

func (c *Client) raw(ctx context.Context, method, path string, params url.Values, b *body) (string, int, error) {
	u := c.URL() + "/api/v2/" + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	var rd io.Reader
	ct := ""
	if b != nil {
		if b.raw != nil {
			rd, ct = bytes.NewReader(b.raw), b.contentType
		} else {
			rd, ct = strings.NewReader(b.form.Encode()), "application/x-www-form-urlencoded"
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return "", 0, err
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	return string(text), resp.StatusCode, err
}

// Login with the configured username and password.
func (c *Client) Login(ctx context.Context) error {
	if c.Username == "" {
		return &Error{"qBittorrent wants a login: set qbittorrent.username and password", 403}
	}
	text, status, err := c.raw(ctx, "POST", "auth/login", nil,
		&body{form: url.Values{"username": {c.Username}, "password": {c.Password}}})
	if err != nil {
		return err
	}
	if status != 200 || strings.TrimSpace(text) != "Ok." {
		return &Error{"qBittorrent rejected the username or password", 403}
	}
	return nil
}

// Request calls the API; jsonReply decodes the answer.
func (c *Client) Request(ctx context.Context, method, path string, params url.Values, b *body, jsonReply bool) (any, error) {
	text, status, err := c.raw(ctx, method, path, params, b)
	if err != nil {
		return nil, err
	}
	if status == 403 && c.Username != "" {
		if err := c.Login(ctx); err != nil {
			return nil, err
		}
		if text, status, err = c.raw(ctx, method, path, params, b); err != nil {
			return nil, err
		}
	}
	switch {
	case status == 403:
		return nil, &Error{"qBittorrent refused the request (login needed)", 403}
	case status == 404:
		return nil, &Error{fmt.Sprintf("qBittorrent has no %s (or no such torrent)", path), 404}
	case status >= 400:
		t := strings.TrimSpace(text)
		if len(t) > 200 {
			t = t[:200]
		}
		return nil, &Error{fmt.Sprintf("qBittorrent answered %d to %s: %s", status, path, t), status}
	}
	if jsonReply {
		if text == "" {
			return nil, nil
		}
		var v any
		if err := history.Decode([]byte(text), &v); err != nil {
			return nil, err
		}
		return v, nil
	}
	return text, nil
}

func (c *Client) getJSON(ctx context.Context, path string, params url.Values) (any, error) {
	return c.Request(ctx, "GET", path, params, nil, true)
}

func (c *Client) post(ctx context.Context, path string, form url.Values) error {
	_, err := c.Request(ctx, "POST", path, nil, &body{form: form}, false)
	return err
}

func h1(h string) url.Values { return url.Values{"hash": {h}} }

// Version of qBittorrent.
func (c *Client) Version(ctx context.Context) (string, error) {
	v, err := c.Request(ctx, "GET", "app/version", nil, nil, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(v.(string)), nil
}

func listOf(v any, err error) ([]any, error) {
	if err != nil {
		return nil, err
	}
	l, _ := v.([]any)
	if l == nil {
		l = []any{}
	}
	return l, nil
}

func mapOf(v any, err error) (map[string]any, error) {
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// Torrents lists torrents (all, or these hashes).
func (c *Client) Torrents(ctx context.Context, hashes []string) ([]any, error) {
	var params url.Values
	if len(hashes) > 0 {
		params = url.Values{"hashes": {strings.Join(hashes, "|")}}
	}
	return listOf(c.getJSON(ctx, "torrents/info", params))
}

// Transfer totals.
func (c *Client) Transfer(ctx context.Context) (map[string]any, error) {
	return mapOf(c.getJSON(ctx, "transfer/info", nil))
}

// Properties of a torrent.
func (c *Client) Properties(ctx context.Context, h string) (map[string]any, error) {
	return mapOf(c.getJSON(ctx, "torrents/properties", h1(h)))
}

// Files of a torrent.
func (c *Client) Files(ctx context.Context, h string) ([]any, error) {
	return listOf(c.getJSON(ctx, "torrents/files", h1(h)))
}

// Trackers of a torrent.
func (c *Client) Trackers(ctx context.Context, h string) ([]any, error) {
	return listOf(c.getJSON(ctx, "torrents/trackers", h1(h)))
}

// Peers of a torrent.
func (c *Client) Peers(ctx context.Context, h string) (map[string]any, error) {
	m, err := mapOf(c.getJSON(ctx, "sync/torrentPeers", url.Values{"hash": {h}, "rid": {"0"}}))
	if err != nil {
		return nil, err
	}
	return pyx.M(m["peers"]), nil
}

// PieceStates of a torrent.
func (c *Client) PieceStates(ctx context.Context, h string) ([]any, error) {
	return listOf(c.getJSON(ctx, "torrents/pieceStates", h1(h)))
}

// Preferences are qBittorrent's preferences.
func (c *Client) Preferences(ctx context.Context) (map[string]any, error) {
	return mapOf(c.getJSON(ctx, "app/preferences", nil))
}

// SetPreferences changes qBittorrent's preferences.
func (c *Client) SetPreferences(ctx context.Context, prefs map[string]any) error {
	raw, _ := json.Marshal(prefs)
	return c.post(ctx, "app/setPreferences", url.Values{"json": {string(raw)}})
}

// Add a torrent: fields plus an optional .torrent file.
func (c *Client) Add(ctx context.Context, fields [][2]string, torrent []byte, filename string) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, kv := range fields {
		_ = w.WriteField(kv[0], kv[1])
	}
	if torrent != nil {
		if filename == "" {
			filename = "file.torrent"
		}
		hdr := textproto.MIMEHeader{}
		hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="torrents"; filename="%s"`,
			strings.NewReplacer(`"`, "%22", "\\", "\\\\").Replace(filename)))
		hdr.Set("Content-Type", "application/x-bittorrent")
		part, _ := w.CreatePart(hdr)
		_, _ = part.Write(torrent)
	}
	_ = w.Close()
	v, err := c.Request(ctx, "POST", "torrents/add", nil, &body{raw: buf.Bytes(), contentType: w.FormDataContentType()}, false)
	if err != nil {
		return err
	}
	if strings.TrimSpace(v.(string)) == "Fails." {
		return &Error{"qBittorrent refused the torrent (not a valid torrent?)", 415}
	}
	return nil
}

func joinOrAll(hashes []string) string {
	if len(hashes) == 0 {
		return "all"
	}
	return strings.Join(hashes, "|")
}

func (c *Client) verb(ctx context.Context, newVerb, oldVerb string, hashes []string) error {
	form := url.Values{"hashes": {joinOrAll(hashes)}}
	c.mu.Lock()
	legacy := c.legacyVerbs
	c.mu.Unlock()
	if legacy == nil || !*legacy {
		err := c.post(ctx, "torrents/"+newVerb, form)
		if err == nil {
			f := false
			c.mu.Lock()
			c.legacyVerbs = &f
			c.mu.Unlock()
			return nil
		}
		var qe *Error
		if !errors.As(err, &qe) || qe.Status != 404 || (legacy != nil && !*legacy) {
			return err
		}
		t := true
		c.mu.Lock()
		c.legacyVerbs = &t
		c.mu.Unlock()
	}
	return c.post(ctx, "torrents/"+oldVerb, form)
}

// Stop (pause) torrents; none means all.
func (c *Client) Stop(ctx context.Context, hashes []string) error {
	return c.verb(ctx, "stop", "pause", hashes)
}

// Resume (start) torrents; none means all.
func (c *Client) Resume(ctx context.Context, hashes []string) error {
	return c.verb(ctx, "start", "resume", hashes)
}

// Delete torrents.
func (c *Client) Delete(ctx context.Context, hashes []string, deleteFiles bool) error {
	return c.post(ctx, "torrents/delete", url.Values{"hashes": {strings.Join(hashes, "|")},
		"deleteFiles": {strconv.FormatBool(deleteFiles)}})
}

// FilePriority sets files' priority.
func (c *Client) FilePriority(ctx context.Context, h string, ids []int64, prio int64) error {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return c.post(ctx, "torrents/filePrio", url.Values{"hash": {h}, "id": {strings.Join(parts, "|")},
		"priority": {strconv.FormatInt(prio, 10)}})
}

// ShareLimits sets ratio and seeding time limits.
func (c *Client) ShareLimits(ctx context.Context, hashes []string, ratio float64, minutes, inactive int64) error {
	return c.post(ctx, "torrents/setShareLimits", url.Values{"hashes": {strings.Join(hashes, "|")},
		"ratioLimit": {pyx.FloatRepr(ratio)}, "seedingTimeLimit": {strconv.FormatInt(minutes, 10)},
		"inactiveSeedingTimeLimit": {strconv.FormatInt(inactive, 10)}, "shareLimitAction": {"Default"},
		// Required since WebAPI 2.15.3 (shareLimitAction since 2.12.0); older ones ignore both.
		"shareLimitsMode": {"Default"}})
}

// UploadLimit per torrent.
func (c *Client) UploadLimit(ctx context.Context, hashes []string, limit int64) error {
	return c.post(ctx, "torrents/setUploadLimit", url.Values{"hashes": {strings.Join(hashes, "|")},
		"limit": {strconv.FormatInt(limit, 10)}})
}

// DownloadLimit per torrent.
func (c *Client) DownloadLimit(ctx context.Context, hashes []string, limit int64) error {
	return c.post(ctx, "torrents/setDownloadLimit", url.Values{"hashes": {strings.Join(hashes, "|")},
		"limit": {strconv.FormatInt(limit, 10)}})
}

// Simple calls an endpoint that takes only hashes.
func (c *Client) Simple(ctx context.Context, path string, hashes []string) error {
	return c.post(ctx, "torrents/"+path, url.Values{"hashes": {strings.Join(hashes, "|")}})
}

// SetLocation moves torrents.
func (c *Client) SetLocation(ctx context.Context, hashes []string, location string) error {
	return c.post(ctx, "torrents/setLocation", url.Values{"hashes": {strings.Join(hashes, "|")}, "location": {location}})
}

// Shutdown qBittorrent.
func (c *Client) Shutdown(ctx context.Context) error { return c.post(ctx, "app/shutdown", nil) }
