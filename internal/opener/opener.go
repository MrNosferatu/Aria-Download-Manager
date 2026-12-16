// Package opener is what the desktop runs for a .torrent file or a magnet
// link: each argument is added to the manager over its socket, and the
// result is said with a desktop notification.
package opener

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/appstart"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/nativehost"
)

// Names and limits.
const (
	AppName      = "Aria Download Manager"
	DesktopID    = "aria-download-manager.desktop"
	Service      = "aria-download-manager.service"
	MaxFile      = 32 * 1024 * 1024
	StartWait    = 20 * time.Second
	ReplyTimeout = 60 * time.Second
)

// MIMETypes it handles.
var MIMETypes = []string{"application/x-bittorrent", "x-scheme-handler/magnet",
	"application/metalink4+xml", "application/metalink+xml"}

var linkSchemes = []string{"magnet:", "http://", "https://", "ftp://", "ftps://", "sftp://"}

// Error is a message for the user.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func dial(path string) (net.Conn, error) { return net.Dial("unix", path) }

// Connect to the manager, starting the user service if it is not up.
func Connect(socketPath string, start bool) (net.Conn, error) {
	if c, err := dial(socketPath); err == nil {
		return c, nil
	}
	if !start {
		return nil, &Error{fmt.Sprintf("%s is not running (no socket at %s)", AppName, socketPath)}
	}
	started := false
	if p, err := exec.LookPath("systemctl"); err == nil {
		started = exec.Command(p, "--user", "start", Service).Run() == nil
	}
	if !started {
		// No systemd user service: the app's launcher starts the manager.
		launcher := appstart.Launcher()
		if st, err := os.Stat(launcher); err != nil || !st.Mode().IsRegular() {
			return nil, &Error{fmt.Sprintf("%s is not running (no socket at %s)", AppName, socketPath)}
		}
		cmd := exec.Command(launcher, "--manager-only")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		_ = cmd.Start()
	}
	deadline := time.Now().Add(StartWait)
	for time.Now().Before(deadline) {
		if c, err := dial(socketPath); err == nil {
			return c, nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return nil, &Error{fmt.Sprintf("%s is not running and did not start (systemctl --user status %s)", AppName, Service)}
}

// ErrorText is the message in an error reply body.
func ErrorText(body any) string {
	m, ok := body.(map[string]any)
	if !ok {
		if body == nil {
			return ""
		}
		return fmt.Sprint(body)
	}
	detail, has := m["detail"]
	if !has {
		detail = m["error"]
	}
	if l, ok := detail.([]any); ok {
		parts := []string{}
		for _, d := range l {
			if dm, ok := d.(map[string]any); ok {
				if msg, ok := dm["msg"]; ok {
					parts = append(parts, fmt.Sprint(msg))
					continue
				}
			}
			parts = append(parts, fmt.Sprint(d))
		}
		return strings.Join(parts, "; ")
	}
	if detail == nil {
		return ""
	}
	return fmt.Sprint(detail)
}

// Call makes one request over the IPC protocol; returns the reply body.
func Call(c net.Conn, r *bufio.Reader, id int, method, path string, body any) (any, error) {
	msg := map[string]any{"id": id, "method": method, "path": path}
	if body != nil {
		msg["body"] = body
	}
	raw, _ := json.Marshal(msg)
	if _, err := c.Write(append(raw, '\n')); err != nil {
		return nil, err
	}
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var reply map[string]any
			if json.Unmarshal(line, &reply) == nil {
				if rid, ok := reply["id"].(float64); ok && int(rid) == id {
					status, _ := reply["status"].(float64)
					if status >= 200 && status < 300 {
						return reply["body"], nil
					}
					if t := ErrorText(reply["body"]); t != "" {
						return nil, &Error{t}
					}
					return nil, &Error{fmt.Sprintf("the manager answered %d", int(status))}
				}
			}
		}
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return nil, &Error{"the manager did not answer in time"}
			}
			if err == io.EOF {
				return nil, &Error{AppName + " closed the connection"}
			}
			return nil, err
		}
	}
}

// Classify: ("file", path) for a local file, ("link", uri) for something to fetch.
func Classify(arg string) (string, string) {
	low := strings.ToLower(arg)
	if strings.HasPrefix(low, "file://") {
		u, err := url.Parse(arg)
		if err == nil {
			return "file", u.Path
		}
		return "file", arg[7:]
	}
	for _, s := range linkSchemes {
		if strings.HasPrefix(low, s) {
			return "link", arg
		}
	}
	return "file", config.Expand(arg)
}

// FileRequest is the /api/downloads/file body for a .torrent or metalink.
func FileRequest(path string) (map[string]any, error) {
	name := filepath.Base(path)
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &Error{path + ": no such file"}
		}
		return nil, &Error{name + ": " + err.Error()}
	}
	if st.Size() > MaxFile {
		return nil, &Error{name + " is too big to be a torrent"}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, &Error{name + ": " + err.Error()}
	}
	low := strings.ToLower(name)
	trimmed := bytes.TrimLeft(data, " \t\r\n\x0b\x0c")
	var kind string
	switch {
	case strings.HasSuffix(low, ".meta4") || strings.HasSuffix(low, ".metalink") || bytes.HasPrefix(trimmed, []byte("<?xml")):
		kind = "metalink"
	case len(data) > 0 && data[0] == 'd':
		kind = "torrent"
	default:
		return nil, &Error{name + " is not a torrent or metalink file"}
	}
	return map[string]any{"data": base64.StdEncoding.EncodeToString(data), "kind": kind, "filename": name}, nil
}

// Result of one argument.
type Result struct {
	OK  bool
	Msg string
}

// OpenAll adds each argument.
func OpenAll(args []string, socketPath string) []Result {
	type job struct {
		path, label string
		body        map[string]any
	}
	var results []Result
	var jobs []job
	for _, arg := range args {
		kind, value := Classify(arg)
		if kind == "file" {
			body, err := FileRequest(value)
			if err != nil {
				results = append(results, Result{false, err.Error()})
				continue
			}
			jobs = append(jobs, job{"/api/downloads/file", body["filename"].(string), body})
		} else {
			label := value
			if strings.HasPrefix(strings.ToLower(value), "magnet:") {
				label = "magnet link"
			}
			jobs = append(jobs, job{"/api/downloads", label, map[string]any{"uris": []string{value}}})
		}
	}
	if len(jobs) == 0 {
		return results
	}
	c, err := Connect(socketPath, true)
	if err != nil {
		return append(results, Result{false, err.Error()})
	}
	defer c.Close()
	r := bufio.NewReaderSize(c, 1024*1024)
	for i, j := range jobs {
		_ = c.SetDeadline(time.Now().Add(ReplyTimeout))
		if _, err := Call(c, r, i+1, "POST", j.path, j.body); err != nil {
			results = append(results, Result{false, j.label + ": " + err.Error()})
		} else {
			results = append(results, Result{true, "Added " + j.label})
		}
	}
	return results
}

// Notify says something on stdout/stderr and as a desktop notification.
func Notify(title, message string, isError bool) {
	out := os.Stdout
	if isError {
		out = os.Stderr
	}
	fmt.Fprintf(out, "%s: %s\n", title, message)
	p, err := exec.LookPath("notify-send")
	if err != nil {
		return
	}
	icon := "folder-download"
	args := []string{"--app-name", AppName, "--icon"}
	if isError {
		icon = "dialog-error"
		args = append(args, icon, "--urgency", "critical")
	} else {
		args = append(args, icon)
	}
	_ = exec.Command(p, append(args, title, message)...).Run()
}

// ApplicationsDir is $XDG_DATA_HOME/applications.
func ApplicationsDir() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		base = config.Expand("~/.local/share")
	}
	return filepath.Join(base, "applications")
}

// Install writes the launcher and the desktop entry; exe runs `exe open`.
func Install(socketPath, stateDir, exe string) ([]string, error) {
	var report []string
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, err
	}
	launcher := filepath.Join(stateDir, "open")
	script := "#!/bin/sh\n" +
		"# Generated by `aria-download-manager --install-desktop-entry`. Re-run that after\n" +
		"# moving the binary or changing server.socket.\n" +
		fmt.Sprintf("%s='%s' exec '%s' open \"$@\"\n", nativehost.SocketEnv, socketPath, exe)
	if err := os.WriteFile(launcher, []byte(script), 0o755); err != nil {
		return nil, err
	}
	_ = os.Chmod(launcher, 0o755)
	report = append(report, "launcher   "+launcher)
	var b strings.Builder
	for _, c := range launcher {
		if strings.ContainsRune("\\\"`$", c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	entry := filepath.Join(ApplicationsDir(), DesktopID)
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		return report, err
	}
	text := "[Desktop Entry]\nType=Application\nName=" + AppName + "\nGenericName=Download Manager\n" +
		"Comment=Add torrents, magnet links and metalinks to Aria Download Manager\n" +
		"Exec=\"" + b.String() + "\" %U\nIcon=folder-download\nTerminal=false\nNoDisplay=true\n" +
		"Categories=Network;FileTransfer;P2P;\nMimeType=" + strings.Join(MIMETypes, ";") + ";\n"
	if err := os.WriteFile(entry, []byte(text), 0o644); err != nil {
		return report, err
	}
	report = append(report, "desktop    "+entry)
	if p, err := exec.LookPath("update-desktop-database"); err == nil {
		_ = exec.Command(p, filepath.Dir(entry)).Run()
	}
	// File managers find a handler through update-desktop-database's index,
	// which many systems lack (desktop-file-utils not installed): list it in
	// mimeapps.list too, so "Open with" offers it either way. A default the
	// user already chose is left alone.
	list := MimeAppsList()
	if err := Associate(list, DesktopID, MIMETypes); err != nil {
		return report, err
	}
	report = append(report, "associated "+list)
	return report, nil
}

// MimeAppsList is $XDG_CONFIG_HOME/mimeapps.list.
func MimeAppsList() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = config.Expand("~/.config")
	}
	return filepath.Join(base, "mimeapps.list")
}

// Associate puts id first under [Added Associations] for each type in the
// mimeapps.list at path, keeping every other line as it was.
func Associate(path, id string, types []string) error {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(raw) == 0 {
		lines = nil
	}
	const group = "[Added Associations]"
	start, end := -1, len(lines)
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == group {
			start = i
		} else if start >= 0 && i > start && strings.HasPrefix(t, "[") {
			end = i
			break
		}
	}
	if start < 0 {
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, group)
		start, end = len(lines)-1, len(lines)
	}
	done := map[string]bool{}
	for i := start + 1; i < end; i++ {
		key, value, ok := strings.Cut(lines[i], "=")
		key = strings.TrimSpace(key)
		if !ok || !contains(types, key) {
			continue
		}
		ids := []string{id}
		for _, x := range strings.Split(value, ";") {
			if x = strings.TrimSpace(x); x != "" && x != id {
				ids = append(ids, x)
			}
		}
		lines[i] = key + "=" + strings.Join(ids, ";") + ";"
		done[key] = true
	}
	// New lines go after the group's last entry, before any blank lines.
	for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	var add []string
	for _, t := range types {
		if !done[t] {
			add = append(add, t+"="+id+";")
		}
	}
	lines = append(lines[:end], append(add, lines[end:]...)...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// Main is the `open` subcommand.
func Main(args []string, socketPath string) int {
	var clean []string
	for _, a := range args {
		if strings.TrimSpace(a) != "" {
			clean = append(clean, a)
		}
	}
	if len(clean) == 0 {
		Notify(AppName, "Open a .torrent file or a magnet link with it to add the download.", true)
		return 2
	}
	var added, failed []string
	for _, r := range OpenAll(clean, socketPath) {
		if r.OK {
			added = append(added, r.Msg)
		} else {
			failed = append(failed, r.Msg)
		}
	}
	if len(added) > 0 {
		Notify(AppName, strings.Join(added, "\n"), false)
	}
	if len(failed) > 0 {
		Notify(AppName+": not added", strings.Join(failed, "\n"), true)
		return 1
	}
	return 0
}
