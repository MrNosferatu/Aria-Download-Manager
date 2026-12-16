// Package testkit is what the end-to-end tests share: named checks, the
// manager's socket as a client, waiting, and running the app in-process.
package testkit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/app"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/web"
)

// T wraps testing.T with named checks that log PASS/FAIL like a checklist.
type T struct {
	*testing.T
	Passed, Failed int
}

// New checklist.
func New(t *testing.T) *T {
	c := &T{T: t}
	t.Cleanup(func() { t.Logf("%d checks passed, %d failed", c.Passed, c.Failed) })
	return c
}

// Section prints a heading.
func (c *T) Section(name string) { c.Helper(); c.Logf("--- %s", name) }

// Check records one named check; detail is shown when it fails.
func (c *T) Check(name string, ok bool, detail ...any) bool {
	c.Helper()
	if ok {
		c.Passed++
		return true
	}
	c.Failed++
	if len(detail) > 0 {
		c.Errorf("FAIL %s — %s", name, fmt.Sprint(detail...))
	} else {
		c.Errorf("FAIL %s", name)
	}
	return false
}

// Must stops the test when a check that everything after depends on fails.
func (c *T) Must(name string, ok bool, detail ...any) {
	c.Helper()
	if !c.Check(name, ok, detail...) {
		c.FailNow()
	}
}

// WaitFor polls pred until it is true or the time is up.
func WaitFor(timeout time.Duration, pred func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if pred() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// FreePort on 127.0.0.1.
func FreePort() int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// ---- the socket

// Client talks to the manager's socket.
type Client struct {
	Path string
	ids  atomic.Int64
}

// Call one endpoint: its status and decoded body (maps, []any, int64, float64).
func (c *Client) Call(method, path string, body any) (int, any) {
	return c.CallTimeout(method, path, body, 60*time.Second)
}

// CallTimeout is Call with its own timeout; status 0 when the call failed.
func (c *Client) CallTimeout(method, path string, body any, timeout time.Duration) (int, any) {
	conn, err := net.DialTimeout("unix", c.Path, timeout)
	if err != nil {
		return 0, err.Error()
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	id := c.ids.Add(1)
	msg := map[string]any{"id": id, "method": method, "path": path}
	if body != nil {
		msg["body"] = body
	}
	raw, _ := json.Marshal(msg)
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return 0, err.Error()
	}
	r := bufio.NewReaderSize(conn, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return 0, err.Error()
		}
		var reply map[string]any
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if dec.Decode(&reply) != nil {
			continue
		}
		reply = web.Plain(reply).(map[string]any)
		if n, ok := reply["id"].(int64); ok && n == id {
			st, _ := reply["status"].(int64)
			return int(st), reply["body"]
		}
	}
}

// Get, Post and Delete are Call for each method.
func (c *Client) Get(path string) (int, map[string]any) {
	st, b := c.Call("GET", path, nil)
	return st, asMap(b)
}

// Post a JSON body (nil: none).
func (c *Client) Post(path string, body any) (int, map[string]any) {
	st, b := c.Call("POST", path, body)
	return st, asMap(b)
}

// Delete a resource.
func (c *Client) Delete(path string) (int, map[string]any) {
	st, b := c.Call("DELETE", path, nil)
	return st, asMap(b)
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{"_raw": v}
}

// ---- running the app

// Manager is an app running in-process on a config file.
type Manager struct {
	App    *app.App
	Cfg    *config.Config
	Client *Client
	cancel context.CancelFunc
	done   bool
}

// WriteConfig writes data as YAML to path.
func WriteConfig(t testing.TB, path string, data map[string]any) {
	t.Helper()
	raw, err := yaml.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Isolate points HOME and the XDG folders at a temporary folder, so nothing
// the manager writes leaves the test. Returns that folder.
func Isolate(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	for k, sub := range map[string]string{"HOME": "home", "XDG_DATA_HOME": "data", "XDG_CONFIG_HOME": "config",
		"XDG_STATE_HOME": "state", "XDG_RUNTIME_DIR": "run"} {
		p := filepath.Join(dir, sub)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, p)
	}
	t.Setenv("ARIA_DOWNLOAD_MANAGER_SOCKET", "")
	return dir
}

// Start the app on the config file at path and wait for its socket.
func Start(t testing.TB, path string) *Manager {
	t.Helper()
	cfg, err := config.New(path)
	if err != nil {
		t.Fatal(err)
	}
	a := app.New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	if err := a.Start(ctx); err != nil {
		cancel()
		t.Fatalf("manager did not start: %v", err)
	}
	m := &Manager{App: a, Cfg: cfg, Client: &Client{Path: a.IPC.Path}, cancel: cancel}
	t.Cleanup(m.Stop)
	if !WaitFor(15*time.Second, func() bool {
		st, _ := m.Client.CallTimeout("GET", "/api/intake/ping", nil, 2*time.Second)
		return st != 0
	}) {
		t.Fatal("manager socket never answered")
	}
	return m
}

// Stop the app (once).
func (m *Manager) Stop() {
	if m.done {
		return
	}
	m.done = true
	m.cancel()
	m.App.Stop()
}

// Snapshot is the manager's current state, as a client sees it: through
// JSON, integers as int64.
func (m *Manager) Snapshot() map[string]any {
	raw, _ := json.Marshal(m.App.Store.Snapshot())
	v, _ := pyx.Loads(raw)
	return pyx.M(v)
}

// Row is one download's row in the current state, or nil.
func (m *Manager) Row(gid string) map[string]any {
	for _, r := range Rows(m.Snapshot()) {
		if r["gid"] == gid {
			return r
		}
	}
	return nil
}

// RowNamed is the first row with that name, or nil.
func (m *Manager) RowNamed(name string) map[string]any {
	for _, r := range Rows(m.Snapshot()) {
		if r["name"] == name {
			return r
		}
	}
	return nil
}

// Rows of a snapshot.
func Rows(snap map[string]any) []map[string]any {
	switch x := snap["downloads"].(type) {
	case []*state.Row:
		// As a client sees them: through JSON, integers as int64.
		out := make([]map[string]any, 0, len(x))
		for _, r := range x {
			raw, _ := json.Marshal(r)
			v, _ := pyx.Loads(raw)
			out = append(out, pyx.M(v))
		}
		return out
	case []map[string]any:
		return x
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, r := range x {
			if m, ok := r.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// Events are the manager's log, newest last.
func (m *Manager) Events() []map[string]any { return m.App.Store.EventList(1000) }

// Logged: does any event's message contain text?
func (m *Manager) Logged(text string) bool {
	for _, e := range m.Events() {
		if strings.Contains(fmt.Sprint(e["message"]), text) {
			return true
		}
	}
	return false
}

// ---- small helpers for decoded JSON

// M is v as a map (empty when it is not one).
func M(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// L is v as a list.
func L(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []map[string]any:
		out := make([]any, len(x))
		for i, m := range x {
			out[i] = m
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	}
	return nil
}

// S is v as a string (fmt.Sprint; "" for nil).
func S(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// Dump is v as JSON, for failure details.
func Dump(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(raw) > 600 {
		return string(raw[:600]) + "…"
	}
	return string(raw)
}

// Truthy as Python reads a value.
func Truthy(v any) bool { return pyx.Truthy(v) }
