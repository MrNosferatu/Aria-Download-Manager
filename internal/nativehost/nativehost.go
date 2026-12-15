// Package nativehost relays the browser extension to the manager's socket.
//
// An extension cannot open a Unix socket, and its fetch() to 127.0.0.1 goes
// through whatever the browser routes traffic through. Native messaging is
// not network at all: the browser spawns this process and talks to it over
// stdin/stdout (4-byte length frames), and it speaks the manager's IPC
// protocol over the socket.
package nativehost

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

// Names the browsers know the host by.
const (
	HostName           = "aria_download_manager"
	FirefoxExtensionID = "aria-download-manager@fhadwanur"
	SocketEnv          = "ARIA_DOWNLOAD_MANAGER_SOCKET"
	// MaxFrame: Chrome refuses a message from the host larger than 1 MiB.
	MaxFrame  = 1024 * 1024
	PartChars = 128 * 1024
)

// Relay pumps frames between the browser and the socket.
type Relay struct {
	SocketPath string
	in         io.Reader
	out        io.Writer

	outMu   sync.Mutex
	sockMu  sync.Mutex
	sock    net.Conn
	pending map[string]any
	pendMu  sync.Mutex
}

// NewRelay on stdin/stdout.
func NewRelay(socketPath string, in io.Reader, out io.Writer) *Relay {
	return &Relay{SocketPath: socketPath, in: in, out: out, pending: map[string]any{}}
}

func idKey(id any) string { raw, _ := json.Marshal(id); return string(raw) }

func (r *Relay) readFrame() ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r.in, header[:]); err != nil {
		return nil, err
	}
	n := binary.NativeEndian.Uint32(header[:])
	data := make([]byte, n)
	if _, err := io.ReadFull(r.in, data); err != nil {
		return nil, err
	}
	return data, nil
}

func (r *Relay) writeRaw(payload []byte) error {
	var header [4]byte
	binary.NativeEndian.PutUint32(header[:], uint32(len(payload)))
	if _, err := r.out.Write(header[:]); err != nil {
		return err
	}
	_, err := r.out.Write(payload)
	return err
}

// WriteLine sends one manager reply to the browser, in parts if too big.
func (r *Relay) WriteLine(line string) error {
	r.outMu.Lock()
	defer r.outMu.Unlock()
	if len(line)+4 <= MaxFrame {
		return r.writeRaw([]byte(line))
	}
	runes := []rune(line)
	for start := 0; start < len(runes); start += PartChars {
		end := start + PartChars
		if end > len(runes) {
			end = len(runes)
		}
		piece, _ := json.Marshal(map[string]any{"part": string(runes[start:end]), "more": end < len(runes)})
		if err := r.writeRaw(piece); err != nil {
			return err
		}
	}
	return nil
}

func (r *Relay) writeMessage(m any) error {
	raw, _ := json.Marshal(m)
	return r.WriteLine(string(raw))
}

func (r *Relay) fail(id any, msg string) {
	_ = r.writeMessage(map[string]any{"id": id, "status": 503, "body": map[string]any{"ok": false, "error": msg}})
}

func (r *Relay) connect() (net.Conn, error) {
	r.sockMu.Lock()
	defer r.sockMu.Unlock()
	if r.sock != nil {
		return r.sock, nil
	}
	c, err := net.Dial("unix", r.SocketPath)
	if err != nil {
		return nil, err
	}
	r.sock = c
	go r.pump(c)
	return c, nil
}

func (r *Relay) pump(c net.Conn) {
	br := bufio.NewReaderSize(c, 1024*1024)
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\n")
		if line != "" {
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				r.pendMu.Lock()
				delete(r.pending, idKey(m["id"]))
				r.pendMu.Unlock()
				_ = r.WriteLine(line)
			}
		}
		if err != nil {
			break
		}
	}
	r.sockMu.Lock()
	if r.sock == c {
		r.sock = nil
	}
	r.sockMu.Unlock()
	c.Close()
	r.pendMu.Lock()
	ids := make([]any, 0, len(r.pending))
	for _, id := range r.pending {
		ids = append(ids, id)
	}
	r.pending = map[string]any{}
	r.pendMu.Unlock()
	for _, id := range ids {
		r.fail(id, "Aria Download Manager closed the connection")
	}
	// A live event stream ends with the connection: the extension has to ask
	// again once a manager is back.
	_ = r.writeMessage(map[string]any{"event": "disconnected", "data": nil})
}

func strerror(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		s := errno.Error()
		return strings.ToUpper(s[:1]) + s[1:]
	}
	return err.Error()
}

func (r *Relay) handle(raw []byte, m map[string]any) {
	id := m["id"]
	c, err := r.connect()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
			r.fail(id, "Aria Download Manager is not running (no socket at "+r.SocketPath+")")
		} else {
			r.fail(id, "cannot reach Aria Download Manager at "+r.SocketPath+": "+strerror(err))
		}
		return
	}
	r.pendMu.Lock()
	r.pending[idKey(id)] = id
	r.pendMu.Unlock()
	line, _ := json.Marshal(m)
	if _, err := c.Write(append(line, '\n')); err != nil {
		r.pendMu.Lock()
		delete(r.pending, idKey(id))
		r.pendMu.Unlock()
		r.fail(id, "lost Aria Download Manager: "+strerror(err))
	}
}

// Run until the browser closes the port.
func (r *Relay) Run() int {
	for {
		data, err := r.readFrame()
		if err != nil {
			return 0
		}
		var v any
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			continue // not JSON: nothing sensible to answer
		}
		if m, ok := v.(map[string]any); ok {
			r.handle(data, m)
		}
	}
}

// ---- installing the host manifest -----------------------------------------

// FirefoxDirs and ChromiumDirs hold the host manifests.
var (
	FirefoxDirs  = []string{"~/.mozilla/native-messaging-hosts", "~/.librewolf/native-messaging-hosts"}
	ChromiumDirs = []string{"~/.config/google-chrome", "~/.config/google-chrome-beta", "~/.config/chromium",
		"~/.config/BraveSoftware/Brave-Browser", "~/.config/vivaldi", "~/.config/microsoft-edge"}
)

func realpath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	return abs
}

// FindChromiumExtensionIDs are the ids a Chromium browser gave this extension
// when it was loaded unpacked (derived from its path).
func FindChromiumExtensionIDs(profileRoot, extensionDir string) map[string]bool {
	found := map[string]bool{}
	target := realpath(extensionDir)
	matches, _ := filepath.Glob(filepath.Join(profileRoot, "*", "*Preferences"))
	for _, prefs := range matches {
		raw, err := os.ReadFile(prefs)
		if err != nil {
			continue
		}
		var data map[string]any
		if json.Unmarshal(raw, &data) != nil {
			continue
		}
		ext, _ := data["extensions"].(map[string]any)
		settings, _ := ext["settings"].(map[string]any)
		for id, info := range settings {
			im, _ := info.(map[string]any)
			p, _ := im["path"].(string)
			if p != "" && realpath(p) == target {
				found[id] = true
			}
		}
	}
	return found
}

func isDir(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }

func writeJSON(path string, v any) error {
	raw, _ := json.MarshalIndent(v, "", "  ")
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

// Install writes the launcher and every browser's host manifest. exe is the
// manager binary; the launcher runs `exe native-host`.
func Install(socketPath, extensionDir string, chromeIDs []string, stateDir, exe string) ([]string, error) {
	var report []string
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, err
	}
	launcher := filepath.Join(stateDir, "native-host")
	// A wrapper: the manifest cannot pass arguments, and the socket path may
	// not be the default.
	script := "#!/bin/sh\n" +
		"# Generated by `aria-download-manager --install-native-host`. Re-run that after\n" +
		"# moving the binary or changing server.socket.\n" +
		fmt.Sprintf("%s='%s' exec '%s' native-host \"$@\"\n", SocketEnv, socketPath, exe)
	if err := os.WriteFile(launcher, []byte(script), 0o755); err != nil {
		return nil, err
	}
	_ = os.Chmod(launcher, 0o755)
	report = append(report, "launcher   "+launcher)
	base := func() map[string]any {
		return map[string]any{"name": HostName, "description": "Aria Download Manager IPC bridge",
			"path": launcher, "type": "stdio"}
	}
	for _, dir := range FirefoxDirs {
		target := config.Expand(dir)
		// ~/.mozilla is written even before first run; the others only if present.
		if !isDir(filepath.Dir(target)) && !strings.HasPrefix(dir, "~/.mozilla") {
			continue
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return report, err
		}
		m := base()
		m["allowed_extensions"] = []string{FirefoxExtensionID}
		file := filepath.Join(target, HostName+".json")
		if err := writeJSON(file, m); err != nil {
			return report, err
		}
		report = append(report, "firefox    "+file)
	}
	for _, dir := range ChromiumDirs {
		root := config.Expand(dir)
		if !isDir(root) {
			continue
		}
		set := FindChromiumExtensionIDs(root, extensionDir)
		for _, id := range chromeIDs {
			set[id] = true
		}
		ids := make([]string, 0, len(set))
		for id := range set {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		target := filepath.Join(root, "NativeMessagingHosts", HostName+".json")
		if len(ids) == 0 {
			report = append(report, "skipped    "+filepath.Base(root)+": extension not loaded there "+
				"(load it unpacked, or pass --chrome-extension-id)")
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return report, err
		}
		origins := make([]string, len(ids))
		for i, id := range ids {
			origins[i] = "chrome-extension://" + id + "/"
		}
		m := base()
		m["allowed_origins"] = origins
		if err := writeJSON(target, m); err != nil {
			return report, err
		}
		report = append(report, fmt.Sprintf("chromium   %s (%s)", target, strings.Join(ids, ", ")))
	}
	return report, nil
}
