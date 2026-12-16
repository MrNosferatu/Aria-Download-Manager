package app_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/ipc"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/nativehost"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/opener"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
)

// lineClient is the line protocol as the widget speaks it.
type lineClient struct {
	conn net.Conn
	r    *bufio.Reader
	next int
}

func dialLine(t *testing.T, path string) *lineClient {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	return &lineClient{conn: c, r: bufio.NewReaderSize(c, 1<<20)}
}

func (l *lineClient) send(method, path string, body any) int {
	l.next++
	m := map[string]any{"id": l.next, "method": method, "path": path}
	if body != nil {
		m["body"] = body
	}
	raw, _ := json.Marshal(m)
	_, _ = l.conn.Write(append(raw, '\n'))
	return l.next
}

func (l *lineClient) read(timeout time.Duration) map[string]any {
	_ = l.conn.SetReadDeadline(time.Now().Add(timeout))
	line, err := l.r.ReadBytes('\n')
	if err != nil {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(line, &m)
	return m
}

func (l *lineClient) call(method, path string, body any) map[string]any {
	id := l.send(method, path, body)
	for {
		m := l.read(5 * time.Second)
		if m == nil || m["id"] == float64(id) {
			return m
		}
	}
}

// tcpListenPorts this process listens on, from /proc.
func tcpListenPorts() map[int]bool {
	inodes := map[string]bool{}
	fds, _ := os.ReadDir("/proc/self/fd")
	for _, fd := range fds {
		target, err := os.Readlink("/proc/self/fd/" + fd.Name())
		if err == nil && strings.HasPrefix(target, "socket:[") {
			inodes[target[8:len(target)-1]] = true
		}
	}
	ports := map[int]bool{}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		raw, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		for _, line := range lines[1:] {
			f := strings.Fields(line)
			if len(f) > 9 && f[3] == "0A" && inodes[f[9]] {
				hex := f[1][strings.LastIndex(f[1], ":")+1:]
				p, _ := strconv.ParseInt(hex, 16, 32)
				ports[int(p)] = true
			}
		}
	}
	return ports
}

func frame(m any) []byte {
	raw, _ := json.Marshal(m)
	out := make([]byte, 4, 4+len(raw))
	binary.NativeEndian.PutUint32(out, uint32(len(raw)))
	return append(out, raw...)
}

// frameReader reads native-messaging replies, reassembling split ones.
type frameReader struct{ ch chan map[string]any }

func newFrameReader(r io.Reader) *frameReader {
	fr := &frameReader{ch: make(chan map[string]any, 64)}
	go func() {
		defer close(fr.ch)
		buffer := ""
		for {
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				return
			}
			body := make([]byte, binary.NativeEndian.Uint32(hdr[:]))
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			if part, ok := m["part"].(string); ok {
				buffer += part
				if m["more"] == true {
					continue
				}
				m = nil
				_ = json.Unmarshal([]byte(buffer), &m)
				buffer = ""
			}
			fr.ch <- m
		}
	}()
	return fr
}

func (fr *frameReader) take(n int, timeout time.Duration) []map[string]any {
	var out []map[string]any
	deadline := time.After(timeout)
	for len(out) < n {
		select {
		case m, ok := <-fr.ch:
			if !ok {
				return out
			}
			out = append(out, m)
		case <-deadline:
			return out
		}
	}
	return out
}

type hostProc struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *frameReader
}

func startHost(t *testing.T, socket string) *hostProc {
	t.Helper()
	cmd := testkit.ManagerCmd("native-host")
	cmd.Env = append(cmd.Env, nativehost.SocketEnv+"="+socket)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return &hostProc{cmd: cmd, in: in, out: newFrameReader(out)}
}

func waitExit(cmd *exec.Cmd, timeout time.Duration) (int, bool) {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		return cmd.ProcessState.ExitCode(), true
	case <-time.After(timeout):
		return -1, false
	}
}

func TestIPC(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("test-secret", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	sock := filepath.Join(dir, "run", "manager.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := base(dir, fake, "test-secret")
	testkit.M(cfg["server"])["socket"] = sock
	cfg["history"] = map[string]any{"enabled": false, "file": filepath.Join(dir, "history.json")}
	testkit.WriteConfig(t, cfgPath, cfg)
	_ = os.MkdirAll(filepath.Dir(sock), 0o755)
	_ = os.WriteFile(sock, []byte("stale"), 0o644)

	m := testkit.Start(t, cfgPath)
	st, err := os.Stat(sock)
	c.Must("socket is created, replacing a stale file", err == nil && st.Mode()&os.ModeSocket != 0)
	c.Check("socket is private to this user (0600)", st.Mode().Perm() == 0o600, st.Mode().Perm())
	listening := tcpListenPorts()
	delete(listening, fake.Port) // the fake aria2 lives in this process
	c.Check("nothing listens on the network (no TCP port)", len(listening) == 0, listening)

	var inUse *ipc.ErrSocketInUse
	err = ipc.New(nil, state.NewStore(1), sock).Start()
	c.Check("a second manager refuses a live socket", errors.As(err, &inUse), err)

	cl := dialLine(t, sock)
	ping := cl.call("GET", "/api/intake/ping", nil)
	body := testkit.M(ping["body"])
	c.Check("GET routes through the API", ping["status"] == 200.0 && body["ok"] == true, ping)
	c.Check("ping reports the socket path", body["socket"] == sock)
	testkit.WaitFor(10*time.Second, func() bool { return len(testkit.Rows(m.Snapshot())) > 0 })
	stt := cl.call("GET", "/api/state", nil)
	c.Check("state comes back over IPC", len(testkit.L(testkit.M(stt["body"])["downloads"])) >= 3)
	added := cl.call("POST", "/api/downloads", map[string]any{"uris": []any{"https://example.test/ipc.bin"}})
	c.Check("POST with a JSON body works", added["status"] == 200.0 && len(testkit.L(testkit.M(added["body"])["gids"])) > 0, added)
	hist := cl.call("GET", "/api/history?limit=5", nil)
	c.Check("query strings reach the endpoint", hist["status"] == 200.0, hist)
	missing := cl.call("POST", "/api/rules/nope/toggle", nil)
	c.Check("error statuses keep their code and detail",
		missing["status"] == 404.0 && strings.Contains(testkit.Dump(missing["body"]), "no rule named"), missing)
	bad := cl.call("POST", "/api/downloads", map[string]any{"uris": []any{}})
	c.Check("validation errors come back as 400", bad["status"] == 400.0, bad)

	sub := cl.call("SUBSCRIBE", "", nil)
	c.Check("subscribe is acknowledged", sub["status"] == 200.0)
	first, second := cl.read(5*time.Second), cl.read(5*time.Second)
	c.Check("stream opens with a state frame", first["event"] == "state")
	c.Check("then the event backlog", second["event"] == "backlog")
	cl.send("POST", "/api/global/pause-all", nil)
	seenEvent, seenReply := false, false
	for range 40 {
		msg := cl.read(5 * time.Second)
		if msg == nil {
			break
		}
		seenEvent = seenEvent || msg["event"] == "state"
		seenReply = seenReply || msg["id"] == float64(cl.next)
		if seenEvent && seenReply {
			break
		}
	}
	c.Check("replies and live frames share one connection", seenEvent && seenReply)
	cl.call("UNSUBSCRIBE", "", nil)
	cl.conn.Close()

	conc := dialLine(t, sock)
	conc.send("POST", "/api/media/probe", map[string]any{"url": "http://10.255.255.1/never.m3u8"})
	fast := conc.send("GET", "/api/intake/ping", nil)
	reply := conc.read(5 * time.Second)
	c.Check("a slow request does not block a fast one", reply != nil && reply["id"] == float64(fast), reply)
	conc.conn.Close()

	// --- the native-messaging host
	host := startHost(t, sock)
	_, _ = host.in.Write(frame(map[string]any{"id": "a", "method": "GET", "path": "/api/intake/ping"}))
	_, _ = host.in.Write(frame(map[string]any{"id": "b", "method": "POST", "path": "/api/intake/add",
		"body": map[string]any{"url": "https://example.test/from-browser.iso", "cookie": "s=1"}}))
	byID := map[any]map[string]any{}
	for _, r := range host.out.take(2, 10*time.Second) {
		byID[r["id"]] = r
	}
	c.Check("host relays a ping", byID["a"]["status"] == 200.0, byID)
	c.Check("host relays an intake add", testkit.M(byID["b"]["body"])["count"] == 1.0, byID)

	bigLine, _ := json.Marshal(map[string]any{"id": "big", "status": 200, "body": map[string]any{"blob": strings.Repeat("x", 1_500_000)}})
	var buf bytes.Buffer
	_ = nativehost.NewRelay("unused", nil, &buf).WriteLine(string(bigLine))
	raw := buf.Bytes()
	var frames []map[string]any
	allSmall := true
	for pos := 0; pos < len(raw); {
		n := int(binary.NativeEndian.Uint32(raw[pos:]))
		var f map[string]any
		_ = json.Unmarshal(raw[pos+4:pos+4+n], &f)
		frames = append(frames, f)
		allSmall = allSmall && n < 1024*1024
		pos += 4 + n
	}
	c.Check("a reply over 1 MiB is split into frames under 1 MiB", len(frames) > 1 && allSmall)
	var joined strings.Builder
	for _, f := range frames {
		joined.WriteString(testkit.S(f["part"]))
	}
	c.Check("and reassembles exactly", joined.String() == string(bigLine))
	host.in.Close()
	code, ok := waitExit(host.cmd, 5*time.Second)
	c.Check("host exits when the browser closes the port", ok && code == 0, code)

	// The manager going away must reach the extension with nothing pending.
	briefPath := filepath.Join(dir, "brief.sock")
	brief, err := net.Listen("unix", briefPath)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		conn, err := brief.Accept()
		if err != nil {
			return
		}
		line, _ := bufio.NewReader(conn).ReadBytes('\n')
		var req map[string]any
		_ = json.Unmarshal(line, &req)
		out, _ := json.Marshal(map[string]any{"id": req["id"], "status": 200, "body": map[string]any{"ok": true}})
		_, _ = conn.Write(append(out, '\n'))
		conn.Close()
		brief.Close()
	}()
	short := startHost(t, briefPath)
	_, _ = short.in.Write(frame(map[string]any{"id": 1, "method": "SUBSCRIBE"}))
	got := short.out.take(2, 10*time.Second)
	c.Check("host reports the manager closing the socket",
		len(got) == 2 && got[0]["id"] == 1.0 && got[1]["event"] == "disconnected", got)
	short.in.Close()
	waitExit(short.cmd, 5*time.Second)

	// --- opening a .torrent / magnet from the desktop
	noTools := filepath.Join(dir, "no-tools")
	_ = os.MkdirAll(noTools, 0o755)
	runOpener := func(socket string, args ...string) (int, string, string) {
		cmd := testkit.ManagerCmd(append([]string{"open"}, args...)...)
		cmd.Env = append(cmd.Env, "PATH="+noTools, nativehost.SocketEnv+"="+socket)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
	}
	torrent := filepath.Join(dir, "opened thing.torrent")
	_ = os.WriteFile(torrent, []byte("d4:infod4:name5:thing12:piece lengthi16384e6:pieces0:6:lengthi1eee"), 0o644)
	code2, out, errOut := runOpener(sock, "file://"+strings.ReplaceAll(torrent, " ", "%20"))
	c.Check("a file:// .torrent is added", code2 == 0 && strings.Contains(out, "Added opened thing.torrent"), out+errOut)
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)
	code2, out, errOut = runOpener(sock, magnet, torrent)
	c.Check("a magnet and a plain path in one go", code2 == 0 && strings.Count(out, "Added") == 2, out+errOut)
	junk := filepath.Join(dir, "notes.txt")
	_ = os.WriteFile(junk, []byte("hello"), 0o644)
	code2, _, errOut = runOpener(sock, junk, filepath.Join(dir, "gone.torrent"))
	c.Check("a file that is not a torrent, and a missing one, fail clearly",
		code2 == 1 && strings.Contains(errOut, "not a torrent") && strings.Contains(errOut, "no such file"), errOut)
	code2, _, errOut = runOpener(filepath.Join(dir, "x.sock"), magnet)
	c.Check("no manager: the opener says it is not running", code2 == 1 && strings.Contains(errOut, "not running"), errOut)

	dead := startHost(t, filepath.Join(dir, "nothing.sock"))
	_, _ = dead.in.Write(frame(map[string]any{"id": 7, "method": "GET", "path": "/api/state"}))
	offline := dead.out.take(1, 10*time.Second)
	c.Check("no manager: the host answers with a clear error", len(offline) == 1 && offline[0]["status"] == 503.0 &&
		strings.Contains(testkit.S(testkit.M(offline[0]["body"])["error"]), "not running"), offline)
	dead.in.Close()
	waitExit(dead.cmd, 5*time.Second)

	m.Stop()
	_, err = os.Lstat(sock)
	c.Check("socket file is removed on shutdown", errors.Is(err, os.ErrNotExist))
}

func TestInstallEntries(t *testing.T) {
	c := testkit.New(t)
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	ext := filepath.Join(dir, "extension")
	_ = os.MkdirAll(ext, 0o755)
	profile := filepath.Join(home, ".config", "chromium", "Default")
	_ = os.MkdirAll(profile, 0o755)
	prefs, _ := json.Marshal(map[string]any{"extensions": map[string]any{"settings": map[string]any{
		"abcdefghijklmnopabcdefghijklmnop": map[string]any{"path": ext},
		"ponmlkjihgfedcbaponmlkjihgfedcba": map[string]any{"path": "/somewhere/else"},
	}}})
	_ = os.WriteFile(filepath.Join(profile, "Secure Preferences"), prefs, 0o644)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	report, err := nativehost.Install("/run/test.sock", ext, nil, filepath.Join(home, "state"), "/usr/bin/aria-download-manager")
	if err != nil {
		t.Fatal(err)
	}
	readJSON := func(p string) map[string]any {
		raw, _ := os.ReadFile(p)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return m
	}
	firefox := readJSON(filepath.Join(home, ".mozilla/native-messaging-hosts/aria_download_manager.json"))
	c.Check("firefox manifest names the gecko id",
		testkit.Dump(firefox["allowed_extensions"]) == `["aria-download-manager@fhadwanur"]`, firefox)
	chromium := readJSON(filepath.Join(home, ".config/chromium/NativeMessagingHosts/aria_download_manager.json"))
	c.Check("chromium manifest finds the unpacked extension's id, and only that one",
		testkit.Dump(chromium["allowed_origins"]) == `["chrome-extension://abcdefghijklmnopabcdefghijklmnop/"]`, chromium)
	launcher := testkit.S(firefox["path"])
	st, err := os.Stat(launcher)
	text, _ := os.ReadFile(launcher)
	c.Check("launcher is executable and carries the socket path",
		err == nil && st.Mode().Perm()&0o100 != 0 && strings.Contains(string(text), "/run/test.sock"))
	_, err = os.Stat(filepath.Join(home, ".config/google-chrome"))
	c.Check("browsers with no profile are left alone", err != nil, report)

	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	if _, err := opener.Install("/run/test.sock", filepath.Join(home, "state"), "/usr/bin/aria-download-manager"); err != nil {
		t.Fatal(err)
	}
	entry, _ := os.ReadFile(filepath.Join(home, "share/applications/aria-download-manager.desktop"))
	c.Check("desktop entry claims torrents, magnets and metalinks",
		strings.Contains(string(entry), "MimeType=application/x-bittorrent;x-scheme-handler/magnet;"), string(entry))
	openLauncher := filepath.Join(home, "state", "open")
	c.Check("desktop entry runs the opener launcher with the URLs",
		strings.Contains(string(entry), "Exec="+openLauncher+" %U"), string(entry))
	assoc, _ := os.ReadFile(filepath.Join(home, ".config", "mimeapps.list"))
	c.Check("and file managers are told it opens them",
		strings.Contains(string(assoc), "[Added Associations]\napplication/x-bittorrent=aria-download-manager.desktop;"), string(assoc))
	st, err = os.Stat(openLauncher)
	text, _ = os.ReadFile(openLauncher)
	c.Check("opener launcher carries the socket path",
		err == nil && st.Mode().Perm()&0o100 != 0 && strings.Contains(string(text), "/run/test.sock"))
}
