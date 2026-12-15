// Package aria2 talks to aria2c over JSON-RPC and runs it as a child process.
package aria2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StatusKeys are requested from tell*; keeps payloads small and stable.
var StatusKeys = []string{
	"gid", "status", "totalLength", "completedLength", "uploadLength",
	"downloadSpeed", "uploadSpeed", "connections", "numSeeders", "seeder",
	"dir", "files", "bittorrent", "errorCode", "errorMessage", "following",
	"followedBy", "belongsTo", "numPieces", "pieceLength", "verifiedLength",
	"verifyIntegrityPending", "infoHash",
}

// DetailKeys adds the piece bitfield.
var DetailKeys = append(append([]string{}, StatusKeys...), "bitfield")

// Error is a JSON-RPC error from aria2 (or a transport failure).
type Error struct {
	Code    any
	Message string
	Method  string
}

func (e *Error) Error() string {
	m := e.Method
	if m == "" {
		m = "aria2"
	}
	return fmt.Sprintf("%s: [%v] %s", m, e.Code, e.Message)
}

// HTTPStatusError: aria2 was reached but answered an HTTP error with no
// JSON-RPC body.
type HTTPStatusError struct {
	Status  int
	Message string
}

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("%d, message='%s'", e.Status, e.Message) }

// Gate is the session pause: while paused nothing added or resumed starts.
type Gate interface {
	Paused() bool
	Hold(gid string)
	Release(gid string) bool
	Held() []string
}

// PrepareFunc adjusts the options of every download added through the client.
type PrepareFunc func(options map[string]any, uris []string, torrent string) map[string]any

// Client is the aria2 JSON-RPC client.
type Client struct {
	Host    string
	Port    int
	Secret  string
	Timeout time.Duration

	ids  atomic.Int64
	http *http.Client

	mu          sync.RWMutex
	prepareAdd  PrepareFunc
	sessionGate Gate
}

// New makes a client.
func New(host string, port int, secret string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{Host: host, Port: port, Secret: secret, Timeout: timeout,
		http: &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8}}}
}

// SetPrepareAdd installs the add hook (seeding.DownloadOnly and friends).
func (c *Client) SetPrepareAdd(f PrepareFunc) { c.mu.Lock(); c.prepareAdd = f; c.mu.Unlock() }

// SetSessionGate installs the session pause.
func (c *Client) SetSessionGate(g Gate) { c.mu.Lock(); c.sessionGate = g; c.mu.Unlock() }

func (c *Client) halted() Gate {
	c.mu.RLock()
	g := c.sessionGate
	c.mu.RUnlock()
	if g != nil && g.Paused() {
		return g
	}
	return nil
}

func (c *Client) prepared(options map[string]any, uris []string, torrent string) map[string]any {
	out := map[string]any{}
	for k, v := range options {
		out[k] = v
	}
	c.mu.RLock()
	f := c.prepareAdd
	c.mu.RUnlock()
	if f == nil {
		return out
	}
	return f(out, uris, torrent)
}

// URL of the JSON-RPC endpoint.
func (c *Client) URL() string {
	host := c.Host
	if host == "0.0.0.0" || host == "::" || host == "" {
		host = "127.0.0.1"
	}
	return "http://" + joinHostPort(host, c.Port) + "/jsonrpc"
}

func joinHostPort(host string, port int) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return host + ":" + strconv.Itoa(port)
}

// Close drops idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) params(params []any) []any {
	base := []any{}
	if c.Secret != "" {
		base = append(base, "token:"+c.Secret)
	}
	return append(base, params...)
}

// post sends a payload and decodes the reply. aria2 answers application
// errors with HTTP 400 and a JSON-RPC error body, so the body is parsed first
// and the status only matters when there is no JSON to read.
func (c *Client) post(ctx context.Context, payload any) (any, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL(), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var data any
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		if resp.StatusCode >= 400 {
			return nil, &HTTPStatusError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
		}
		snippet := string(text)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, &Error{Code: resp.StatusCode, Message: fmt.Sprintf("non-JSON reply from aria2: %q", snippet)}
	}
	return normalize(data), nil
}

// normalize turns json.Number into int64 when integral, else float64.
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			x[k] = normalize(item)
		}
	case []any:
		for i, item := range x {
			x[i] = normalize(item)
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	}
	return v
}

func rpcError(data any, method string) error {
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	e, has := m["error"]
	if !has {
		return nil
	}
	em, _ := e.(map[string]any)
	code := any(int64(-1))
	msg := "unknown"
	if em != nil {
		if v, ok := em["code"]; ok {
			code = v
		}
		if v, ok := em["message"].(string); ok {
			msg = v
		}
	}
	return &Error{Code: code, Message: msg, Method: method}
}

// Call invokes one method.
func (c *Client) Call(ctx context.Context, method string, params ...any) (any, error) {
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      fmt.Sprintf("m%d", c.ids.Add(1)),
		"method":  method,
		"params":  c.params(params),
	}
	data, err := c.post(ctx, body)
	if err != nil {
		return nil, err
	}
	if err := rpcError(data, method); err != nil {
		return nil, err
	}
	if m, ok := data.(map[string]any); ok {
		return m["result"], nil
	}
	return data, nil
}

// MC is one call of a multicall.
type MC struct {
	Method string
	Params []any
}

// Multicall batches calls. Faults yield nil in that slot.
func (c *Client) Multicall(ctx context.Context, calls []MC) ([]any, error) {
	if len(calls) == 0 {
		return []any{}, nil
	}
	spec := make([]any, len(calls))
	for i, call := range calls {
		spec[i] = map[string]any{"methodName": call.Method, "params": c.params(call.Params)}
	}
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      fmt.Sprintf("mc%d", c.ids.Add(1)),
		"method":  "system.multicall",
		"params":  []any{spec},
	}
	data, err := c.post(ctx, body)
	if err != nil {
		return nil, err
	}
	if err := rpcError(data, "system.multicall"); err != nil {
		return nil, err
	}
	m, _ := data.(map[string]any)
	results, _ := m["result"].([]any)
	out := make([]any, 0, len(results))
	for _, item := range results {
		if l, ok := item.([]any); ok && len(l) > 0 {
			out = append(out, l[0])
		} else {
			out = append(out, nil)
		}
	}
	return out, nil
}

// ---- convenience wrappers ---------------------------------------------

func asString(v any, err error) (string, error) {
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

func asMap(v any, err error) (map[string]any, error) {
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func asList(v any, err error) ([]any, error) {
	if err != nil {
		return nil, err
	}
	l, _ := v.([]any)
	return l, nil
}

func strList(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

func withPause(options map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range options {
		out[k] = v
	}
	out["pause"] = "true"
	return out
}

// GetVersion is aria2.getVersion.
func (c *Client) GetVersion(ctx context.Context) (map[string]any, error) {
	return asMap(c.Call(ctx, "aria2.getVersion"))
}

// AddURI adds a download; position < 0 means "at the end".
func (c *Client) AddURI(ctx context.Context, uris []string, options map[string]any, position int) (string, error) {
	gate := c.halted()
	if gate != nil {
		options = withPause(options)
	}
	params := []any{strList(uris), c.prepared(options, uris, "")}
	if position >= 0 {
		params = append(params, position)
	}
	gid, err := asString(c.Call(ctx, "aria2.addUri", params...))
	if err == nil && gate != nil {
		gate.Hold(gid)
	}
	return gid, err
}

// AddTorrent adds a base64 .torrent.
func (c *Client) AddTorrent(ctx context.Context, torrentB64 string, uris []string, options map[string]any, position int) (string, error) {
	gate := c.halted()
	if gate != nil {
		options = withPause(options)
	}
	params := []any{torrentB64, strList(uris), c.prepared(options, nil, torrentB64)}
	if position >= 0 {
		params = append(params, position)
	}
	gid, err := asString(c.Call(ctx, "aria2.addTorrent", params...))
	if err == nil && gate != nil {
		gate.Hold(gid)
	}
	return gid, err
}

// AddMetalink adds a base64 metalink.
func (c *Client) AddMetalink(ctx context.Context, metalinkB64 string, options map[string]any, position int) ([]string, error) {
	gate := c.halted()
	if gate != nil {
		options = withPause(options)
	}
	params := []any{metalinkB64, c.prepared(options, nil, "")}
	if position >= 0 {
		params = append(params, position)
	}
	l, err := asList(c.Call(ctx, "aria2.addMetalink", params...))
	if err != nil {
		return nil, err
	}
	gids := make([]string, 0, len(l))
	for _, g := range l {
		if s, ok := g.(string); ok {
			gids = append(gids, s)
			if gate != nil {
				gate.Hold(s)
			}
		}
	}
	return gids, nil
}

// TellStatus with optional keys.
func (c *Client) TellStatus(ctx context.Context, gid string, keys []string) (map[string]any, error) {
	if len(keys) > 0 {
		return asMap(c.Call(ctx, "aria2.tellStatus", gid, strList(keys)))
	}
	return asMap(c.Call(ctx, "aria2.tellStatus", gid))
}

// Pause one download. Held by a paused session it is paused underneath
// already: pausing it now means it stays paused when the session resumes.
func (c *Client) Pause(ctx context.Context, gid string, force bool) (string, error) {
	if gate := c.halted(); gate != nil && gate.Release(gid) {
		return gid, nil
	}
	method := "aria2.pause"
	if force {
		method = "aria2.forcePause"
	}
	return asString(c.Call(ctx, method, gid))
}

// Unpause one download (with the session, when the session is paused).
func (c *Client) Unpause(ctx context.Context, gid string) (string, error) {
	if gate := c.halted(); gate != nil {
		st, err := c.TellStatus(ctx, gid, []string{"status"})
		if err != nil {
			return "", err
		}
		if st["status"] == "paused" {
			gate.Hold(gid)
		}
		return gid, nil
	}
	return asString(c.Call(ctx, "aria2.unpause", gid))
}

// Remove a download.
func (c *Client) Remove(ctx context.Context, gid string, force bool) (string, error) {
	method := "aria2.remove"
	if force {
		method = "aria2.forceRemove"
	}
	return asString(c.Call(ctx, method, gid))
}

// RemoveResult drops a stopped download's record.
func (c *Client) RemoveResult(ctx context.Context, gid string) (string, error) {
	return asString(c.Call(ctx, "aria2.removeDownloadResult", gid))
}

// ChangeOption on one download.
func (c *Client) ChangeOption(ctx context.Context, gid string, options map[string]any) (string, error) {
	return asString(c.Call(ctx, "aria2.changeOption", gid, options))
}

// GetOption of one download.
func (c *Client) GetOption(ctx context.Context, gid string) (map[string]any, error) {
	return asMap(c.Call(ctx, "aria2.getOption", gid))
}

// ChangeGlobalOption.
func (c *Client) ChangeGlobalOption(ctx context.Context, options map[string]any) (string, error) {
	return asString(c.Call(ctx, "aria2.changeGlobalOption", options))
}

// GetGlobalOption.
func (c *Client) GetGlobalOption(ctx context.Context) (map[string]any, error) {
	return asMap(c.Call(ctx, "aria2.getGlobalOption"))
}

// ChangePosition in the queue.
func (c *Client) ChangePosition(ctx context.Context, gid string, pos int, how string) (any, error) {
	if how == "" {
		how = "POS_SET"
	}
	return c.Call(ctx, "aria2.changePosition", gid, pos, how)
}

// GetURIs of a download.
func (c *Client) GetURIs(ctx context.Context, gid string) ([]any, error) {
	return asList(c.Call(ctx, "aria2.getUris", gid))
}

// GetFiles of a download.
func (c *Client) GetFiles(ctx context.Context, gid string) ([]any, error) {
	return asList(c.Call(ctx, "aria2.getFiles", gid))
}

// GetPeers of a torrent.
func (c *Client) GetPeers(ctx context.Context, gid string) ([]any, error) {
	return asList(c.Call(ctx, "aria2.getPeers", gid))
}

// PauseAll.
func (c *Client) PauseAll(ctx context.Context, force bool) (string, error) {
	if gate := c.halted(); gate != nil {
		for _, gid := range gate.Held() {
			if !strings.HasPrefix(gid, "qb-") {
				gate.Release(gid)
			}
		}
	}
	method := "aria2.pauseAll"
	if force {
		method = "aria2.forcePauseAll"
	}
	return asString(c.Call(ctx, method))
}

// UnpauseAll (with the session, when the session is paused).
func (c *Client) UnpauseAll(ctx context.Context) (string, error) {
	if gate := c.halted(); gate != nil {
		rows, err := asList(c.Call(ctx, "aria2.tellWaiting", 0, 1000, strList([]string{"gid", "status"})))
		if err != nil {
			return "", err
		}
		for _, r := range rows {
			if row, ok := r.(map[string]any); ok && row["status"] == "paused" {
				if gid, ok := row["gid"].(string); ok {
					gate.Hold(gid)
				}
			}
		}
		return "OK", nil
	}
	return asString(c.Call(ctx, "aria2.unpauseAll"))
}

// PurgeResults drops all stopped records.
func (c *Client) PurgeResults(ctx context.Context) (string, error) {
	return asString(c.Call(ctx, "aria2.purgeDownloadResult"))
}

// SaveSession writes the session file.
func (c *Client) SaveSession(ctx context.Context) (string, error) {
	return asString(c.Call(ctx, "aria2.saveSession"))
}

// Shutdown aria2c.
func (c *Client) Shutdown(ctx context.Context, force bool) (string, error) {
	method := "aria2.shutdown"
	if force {
		method = "aria2.forceShutdown"
	}
	return asString(c.Call(ctx, method))
}
