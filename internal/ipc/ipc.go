// Package ipc is the manager's only interface: newline-delimited JSON over a
// Unix socket (mode 0600, private to this user; nothing proxies it).
//
//	-> {"id": 1, "method": "GET",  "path": "/api/state"}
//	<- {"id": 1, "status": 200, "body": {...}}
//	-> {"id": 3, "method": "SUBSCRIBE"}
//	<- {"id": 3, "status": 200, "body": {"ok": true}}
//	<- {"event": "state",   "data": {...}}       # then live frames
//	<- {"event": "backlog", "data": [...]}
//	-> {"id": 4, "method": "UNSUBSCRIBE"}
//
// Requests on one connection run concurrently.
package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// LineLimit: a .torrent sent as base64 can be a few MiB.
const LineLimit = 64 * 1024 * 1024

// DefaultSocketPath is $XDG_RUNTIME_DIR/aria-download-manager.sock, with
// fallbacks for sessions that have no runtime dir.
func DefaultSocketPath() string {
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		candidate := fmt.Sprintf("/run/user/%d", os.Getuid())
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			runtime = candidate
		}
	}
	if runtime != "" {
		return filepath.Join(runtime, "aria-download-manager.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("aria-download-manager-%d.sock", os.Getuid()))
}

// SocketPathFor is server.socket, else the default.
func SocketPathFor(cfg *config.Config) string {
	if s := strings.TrimSpace(cfg.Str("server.socket", "")); s != "" {
		return config.Expand(s)
	}
	return DefaultSocketPath()
}

// Handler runs one request.
type Handler interface {
	Serve(ctx context.Context, method, path string, body []byte) (int, any)
}

// ErrSocketInUse: another manager is already answering on the socket.
type ErrSocketInUse struct{ Path string }

func (e *ErrSocketInUse) Error() string {
	return "another Aria Download Manager is already listening on " + e.Path
}

// Server is the socket server.
type Server struct {
	handler Handler
	store   *state.Store
	Path    string

	mu    sync.Mutex
	ln    net.Listener
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

// New makes a server.
func New(h Handler, store *state.Store, path string) *Server {
	return &Server{handler: h, store: store, Path: path, conns: map[net.Conn]struct{}{}}
}

func isLive(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Start listens.
func (s *Server) Start() error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(s.Path); err == nil {
		if isLive(s.Path) {
			return &ErrSocketInUse{s.Path}
		}
		_ = os.Remove(s.Path) // left behind by a manager that did not exit cleanly
	}
	// Created 0600 from the start: no window in which another user could connect.
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", s.Path)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns[c] = struct{}{}
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.serve(c)
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
			}()
		}
	}()
	return nil
}

// Stop closes the listener and every connection, and removes the socket.
func (s *Server) Stop() {
	s.mu.Lock()
	ln := s.ln
	s.ln = nil
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	if ln == nil {
		return
	}
	ln.Close()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	_ = os.Remove(s.Path)
}

// Encode is JSON without HTML escaping, newline-terminated.
func Encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type conn struct {
	c       net.Conn
	writeMu sync.Mutex
	closed  bool
}

func (c *conn) write(msg any) error {
	raw, err := Encode(msg)
	if err != nil {
		m, ok := msg.(map[string]any)
		if !ok {
			return err
		}
		if _, reply := m["status"]; !reply {
			return err
		}
		raw, _ = Encode(map[string]any{"id": m["id"], "status": 500,
			"body": map[string]any{"ok": false, "error": "internal error: " + err.Error()}})
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	_, err = c.c.Write(raw)
	return err
}

// readLine reads one line up to LineLimit; errTooLarge past it.
var errTooLarge = errors.New("request too large")

func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > LineLimit {
			return nil, errTooLarge
		}
		line = append(line, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if err == io.EOF && len(line) > 0 {
				return line, nil
			}
			return nil, err
		}
		return line, nil
	}
}

func (s *Server) serve(nc net.Conn) {
	c := &conn{c: nc}
	ctx, cancel := context.WithCancel(context.Background())
	var subCancel context.CancelFunc
	var subDone chan struct{}
	defer func() {
		cancel()
		if subCancel != nil {
			subCancel()
		}
		c.writeMu.Lock()
		c.closed = true
		c.writeMu.Unlock()
		nc.Close()
	}()
	r := bufio.NewReaderSize(nc, 64*1024)
	for {
		line, err := readLine(r)
		if err == errTooLarge {
			_ = c.write(map[string]any{"id": nil, "status": 413,
				"body": map[string]any{"ok": false, "error": "request too large"}})
			return
		}
		if err != nil {
			return
		}
		var request map[string]any
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&request); err != nil || request == nil {
			msg := "not an object"
			if err != nil {
				msg = err.Error()
			}
			_ = c.write(map[string]any{"id": nil, "status": 400,
				"body": map[string]any{"ok": false, "error": "bad request line: " + msg}})
			continue
		}
		id := request["id"]
		method := strings.ToUpper(strOr(request["method"], "GET"))
		switch method {
		case "SUBSCRIBE":
			running := false
			if subDone != nil {
				select {
				case <-subDone:
				default:
					running = true
				}
			}
			if !running {
				sctx, sc := context.WithCancel(ctx)
				subCancel = sc
				subDone = make(chan struct{})
				go s.stream(sctx, c, subDone)
			}
			_ = c.write(map[string]any{"id": id, "status": 200, "body": map[string]any{"ok": true}})
			continue
		case "UNSUBSCRIBE":
			if subCancel != nil {
				subCancel()
				subCancel, subDone = nil, nil
			}
			_ = c.write(map[string]any{"id": id, "status": 200, "body": map[string]any{"ok": true}})
			continue
		}
		path := strOr(request["path"], "/")
		var body []byte
		if b, ok := request["body"]; ok && b != nil {
			body, _ = json.Marshal(b)
		}
		go func() {
			status, out := s.handler.Serve(ctx, method, path, body)
			_ = c.write(map[string]any{"id": id, "status": status, "body": out})
		}()
	}
}

func strOr(v any, def string) string {
	if v == nil {
		return def
	}
	switch x := v.(type) {
	case string:
		if x == "" {
			return def
		}
		return x
	case json.Number:
		return x.String()
	}
	return fmt.Sprint(v)
}

func (s *Server) stream(ctx context.Context, c *conn, done chan struct{}) {
	defer close(done)
	ch := s.store.Subscribe()
	defer s.store.Unsubscribe(ch)
	if c.write(map[string]any{"event": "state", "data": s.store.Snapshot()}) != nil {
		return
	}
	if c.write(map[string]any{"event": "backlog", "data": s.store.EventList(60)}) != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-ch:
			typ := m.Type
			if typ == "" {
				typ = "message"
			}
			if c.write(map[string]any{"event": typ, "data": m.Data}) != nil {
				return
			}
			if typ == "shutdown" {
				// Ends the connection so the client reconnects to the next manager.
				c.c.Close()
				return
			}
		}
	}
}
