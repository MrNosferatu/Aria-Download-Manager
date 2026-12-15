//go:build android_e2e

// End to end against the real Android agent (the AB Download Manager fork) in
// an emulator. Started by tests/android/run.sh, which installs the app and
// pairs it through its UI:
//
//	go test -tags android_e2e -run TestAndroid -timeout 60m ./internal/app/
//
// The manager (in-process), a relay and a web server run on this machine; the
// app reaches them at 10.0.2.2, the manager reaches the app's LAN server
// through `adb forward`. RELAY_URL (as the emulator sees it) and RELAY_TOKEN
// use another relay, e.g. the deployed one through an SSH tunnel.
package app_test

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/relay"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/remote"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/torrentkit"
)

const androidPkg = "com.abdownloadmanager.debug"

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func adbPath() string {
	return envOr("ADB", filepath.Join(os.Getenv("HOME"), "Android/Sdk/platform-tools/adb"))
}

func adb(args ...string) string {
	out, _ := exec.Command(adbPath(), args...).Output()
	return string(out)
}

func waitFile(path string, timeout time.Duration) string {
	end := time.Now().Add(timeout)
	for time.Now().Before(end) {
		if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(500 * time.Millisecond)
	}
	return ""
}

// webSeedTorrent: a multi-file torrent whose only source is an HTTP web seed
// (BEP 19), so the phone downloads real torrent data with no peers.
func webSeedTorrent(name string, paths []string, content map[string][]byte, seed string) []byte {
	const piece = 64 * 1024
	var blob []byte
	files := []any{}
	for _, p := range paths {
		blob = append(blob, content[p]...)
		parts := []any{}
		for _, s := range strings.Split(p, "/")[1:] {
			parts = append(parts, s)
		}
		files = append(files, map[string]any{"length": len(content[p]), "path": parts})
	}
	var pieces []byte
	for i := 0; i < len(blob); i += piece {
		sum := sha1.Sum(blob[i:min(i+piece, len(blob))])
		pieces = append(pieces, sum[:]...)
	}
	info := map[string]any{"name": name, "piece length": piece, "pieces": pieces, "files": files}
	return torrentkit.Bencode(map[string]any{"info": info, "url-list": []any{seed}, "announce": "http://127.0.0.1:1/announce"})
}

func rangeStart(r *http.Request, size int) (int, int, bool) {
	rng := r.Header.Get("Range")
	if rng == "" {
		return 0, size - 1, false
	}
	a, b, _ := strings.Cut(strings.SplitN(rng, "=", 2)[1], "-")
	start, _ := strconv.Atoi(a)
	end := size - 1
	if b != "" {
		end, _ = strconv.Atoi(b)
	}
	return start, end, true
}

func androidWeb(port int, files, seeded map[string][]byte) *http.Server {
	delay, _ := strconv.ParseFloat(envOr("WEB_DELAY", "0.25"), 64)
	mux := http.NewServeMux()
	mux.HandleFunc("/seed/", func(w http.ResponseWriter, r *http.Request) {
		data, ok := seeded[strings.TrimPrefix(r.URL.Path, "/seed/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		start, end, partial := rangeStart(r, len(data))
		w.Header().Set("Accept-Ranges", "bytes")
		if partial {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = w.Write(data[start : end+1])
	})
	mux.HandleFunc("/f/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/f/")
		data, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(name, "private") && r.Header.Get("Cookie") != "session=ok" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		start, _, partial := rangeStart(r, len(data))
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)-start))
		if partial && start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
		}
		fl, _ := w.(http.Flusher)
		for i := start; i < len(data); i += 64 * 1024 {
			if _, err := w.Write(data[i:min(i+64*1024, len(data))]); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			if delay > 0 && strings.HasPrefix(name, "slow") {
				time.Sleep(time.Duration(delay * float64(time.Second)))
			}
		}
	})
	srv := &http.Server{Addr: net.JoinHostPort("0.0.0.0", strconv.Itoa(port)), Handler: mux}
	go func() { _ = srv.ListenAndServe() }()
	return srv
}

func TestAndroid(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	work := envOr("E2E_DIR", "/tmp/adm-android-e2e")
	relayPort, _ := strconv.Atoi(envOr("RELAY_PORT", "17340"))
	webPort, _ := strconv.Atoi(envOr("WEB_PORT", "17341"))
	lanFwd := envOr("LAN_FWD", "17339")
	relayToken, relayURL := os.Getenv("RELAY_TOKEN"), os.Getenv("RELAY_URL")
	_ = os.MkdirAll(work, 0o755)
	flags, _ := filepath.Glob(filepath.Join(work, "*.flag"))
	for _, f := range flags {
		_ = os.Remove(f)
	}
	flag := func(name string) { _ = os.WriteFile(filepath.Join(work, name), []byte("1"), 0o644) }
	tmp := t.TempDir()

	files := map[string][]byte{"small.bin": randomBytes(300_000), "private.bin": randomBytes(120_000),
		"slow.bin": randomBytes(4_000_000), "offline.bin": randomBytes(90_000)}
	showPaths := []string{"Show/s1/e1.mkv", "Show/s1/e2.mkv", "Show/extras/skip.txt"}
	show := map[string][]byte{showPaths[0]: randomBytes(700_000), showPaths[1]: randomBytes(450_000), showPaths[2]: randomBytes(90_000)}
	files["show.torrent"] = webSeedTorrent("Show", showPaths, show, fmt.Sprintf("http://10.0.2.2:%d/seed/", webPort))
	web := androidWeb(webPort, files, show)
	defer web.Close()
	baseURL := fmt.Sprintf("http://10.0.2.2:%d/f", webPort)

	if relayURL == "" {
		mb, err := relay.OpenMailbox(filepath.Join(tmp, "relay.db"))
		if err != nil {
			t.Fatal(err)
		}
		rl := relay.New(mb, relay.DefaultSettings())
		rsrv := &http.Server{Addr: net.JoinHostPort("0.0.0.0", strconv.Itoa(relayPort)), Handler: rl.Handler()}
		go func() { _ = rsrv.ListenAndServe() }()
		defer rsrv.Close()
		defer rl.Shutdown()
	}
	// The relay as the phone sees it: this machine's LAN address, which this
	// machine reaches as well (a link the phone hands over is used as is).
	hostIP := "10.0.2.2"
	if addrs := remote.LanAddresses(); len(addrs) > 0 {
		hostIP = addrs[0]
	}
	relayPhone := relayURL
	if relayPhone == "" {
		relayPhone = fmt.Sprintf("ws://%s:%d%s", hostIP, relayPort, relay.Path)
	}
	_ = os.WriteFile(filepath.Join(work, "relay_phone.txt"), []byte(relayPhone), 0o644)

	fake, err := fakearia2.Serve("s", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	cfgPath := filepath.Join(tmp, "config.yaml")
	cfg := base(tmp, fake, "s")
	cfg["poll_interval"] = 0.25
	testkit.M(cfg["aria2"])["options"] = map[string]any{"dir": filepath.Join(tmp, "downloads")}
	cfg["history"] = map[string]any{"enabled": false}
	cfg["rules_enabled"] = false
	copies := filepath.Join(tmp, "copies")
	cfg["remote"] = map[string]any{"copy_dir": copies, "auto_copy": true}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	defer m.Stop()

	call := func(method, path string, body any) (int, map[string]any) {
		st, b := m.Client.CallTimeout(method, path, body, 150*time.Second)
		return st, testkit.M(b)
	}
	row := func(gid string) map[string]any { return m.Row(gid) }
	rem := func(gid string) map[string]any { return testkit.M(row(gid)["remote"]) }
	status := func(gid string) string { return testkit.S(row(gid)["status"]) }
	device := func() map[string]any {
		if d := testkit.L(testkit.M(m.Snapshot()["remote"])["devices"]); len(d) > 0 {
			return testkit.M(d[0])
		}
		return map[string]any{}
	}
	link := func() string { return testkit.S(device()["link"]) }
	wait := func(secs float64, pred func() bool) bool {
		return testkit.WaitFor(time.Duration(secs*float64(time.Second)), pred)
	}
	gidOf := func(body map[string]any) string {
		if g := testkit.L(body["gids"]); len(g) > 0 {
			return testkit.S(g[0])
		}
		return ""
	}
	add := func(body map[string]any) (int, map[string]any, string) {
		body["target"] = "phone"
		st, b := call("POST", "/api/intake/add", body)
		return st, b, gidOf(b)
	}
	copied := func(gid string) bool { return testkit.Truthy(rem(gid)["copied"]) }
	copyOf := func(prefix string) []byte {
		got, _ := filepath.Glob(filepath.Join(copies, prefix+"*"))
		if len(got) == 0 {
			return nil
		}
		b, _ := os.ReadFile(got[0])
		return b
	}

	flag("ready.flag")
	t.Log("waiting for the pairing link in", filepath.Join(work, "link.txt"))
	pairLink := waitFile(filepath.Join(work, "link.txt"), 600*time.Second)
	// 10.0.2.2 is this machine as the emulator sees it; here it is localhost.
	pairLink = strings.ReplaceAll(pairLink, "10.0.2.2", "127.0.0.1")
	t.Log("pairing (accept on the phone)…")
	flag("pairing.flag")
	st, body := call("POST", "/api/remote/pair", map[string]any{"link": pairLink})
	c.Must("paired with the phone", st == 200 && testkit.Truthy(testkit.M(body["device"])["paired"]), body)
	c.Check("the phone shows on the LAN", wait(30, func() bool { return link() == "lan" }), device())

	// ---- a download with cookies
	st, body, gid := add(map[string]any{"url": baseURL + "/private.bin", "filename": "private.bin",
		"cookie": "session=ok", "referer": "http://example.org/"})
	c.Check("sent to the phone", st == 200 && strings.HasPrefix(gid, "rm-"), body)
	c.Check("finished on the phone", wait(90, func() bool { return status(gid) == "complete" }), row(gid))
	c.Check("copied back over the LAN", wait(60, func() bool { return copied(gid) }), row(gid))
	c.Check("the copy matches the original", bytes.Equal(copyOf("private"), files["private.bin"]))

	// ---- a torrent, two of its three files, copied back as its folder
	st, body, tgid := add(map[string]any{"url": baseURL + "/show.torrent",
		"torrentFiles": []string{"Show/s1/e1.mkv", "Show/s1/e2.mkv"}})
	c.Check("a torrent sent to the phone", st == 200 && strings.HasPrefix(tgid, "rm-"), body)
	c.Check("…downloaded there (web seed)", wait(120, func() bool { return status(tgid) == "complete" }), row(tgid))
	c.Check("…only the chosen files counted", i64(row(tgid)["total"]) == 1_150_000 && i64(row(tgid)["numFiles"]) == 2, row(tgid))
	c.Check("…its folder copied back", wait(60, func() bool { return copied(tgid) }), row(tgid))
	top := testkit.S(row(tgid)["path"])
	var got []string
	_ = filepath.Walk(top, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			rel, _ := filepath.Rel(top, p)
			got = append(got, rel)
		}
		return nil
	})
	sort.Strings(got)
	e1, _ := os.ReadFile(filepath.Join(top, "s1/e1.mkv"))
	e2, _ := os.ReadFile(filepath.Join(top, "s1/e2.mkv"))
	c.Check("…with the chosen files intact", strings.Join(got, ",") == "s1/e1.mkv,s1/e2.mkv" &&
		bytes.Equal(e1, show[showPaths[0]]) && bytes.Equal(e2, show[showPaths[1]]), top, got)
	st, body = call("DELETE", "/api/download/"+tgid+"?delete_files=true", nil)
	c.Check("…removed with its files", st == 200 && wait(30, func() bool { return row(tgid) == nil }), body)
	onPhone := func() string { return strings.TrimSpace(adb("shell", "find /sdcard/Download -path '*Show/s1/*'")) }
	c.Check("…gone from the phone too", wait(15, func() bool { return onPhone() == "" }), onPhone())

	// ---- optional: a real magnet, its metadata from the swarm
	// E2E_MAGNET=magnet:?… (a well-seeded legal torrent): stopped once data flows.
	if magnet := os.Getenv("E2E_MAGNET"); magnet != "" {
		st, body, mgid := add(map[string]any{"url": magnet})
		c.Check("a magnet sent to the phone", st == 200 && strings.HasPrefix(mgid, "rm-"), body)
		c.Check("…its metadata from the swarm", wait(240, func() bool { return i64(row(mgid)["total"]) > 0 }), row(mgid))
		c.Check("…and data flowing", wait(240, func() bool { return i64(row(mgid)["completed"]) > 0 }), row(mgid))
		st, body = call("DELETE", "/api/download/"+mgid+"?delete_files=true", nil)
		c.Check("…removed with its files", st == 200 && wait(30, func() bool { return row(mgid) == nil }), body)
	}

	// ---- refused without the cookie
	_, _, gid2 := add(map[string]any{"url": baseURL + "/private.bin", "filename": "nocookie.bin"})
	c.Check("a refused download shows the error", wait(90, func() bool { return status(gid2) == "error" }), row(gid2))
	c.Check("…as http_403", testkit.S(row(gid2)["errorCode"]) == "http_403", row(gid2))
	st, body = call("DELETE", "/api/download/"+gid2, nil)
	c.Check("removing it", st == 200, body)
	c.Check("…goes from the list", wait(30, func() bool { return row(gid2) == nil }))

	// ---- pause / resume of a slow one
	_, _, gid3 := add(map[string]any{"url": baseURL + "/slow.bin", "filename": "slow.bin"})
	c.Check("slow one runs", wait(60, func() bool { return status(gid3) == "active" }), row(gid3))
	c.Check("progress arrives", wait(30, func() bool { return i64(row(gid3)["completed"]) > 0 }), row(gid3))
	st, body = call("POST", "/api/download/"+gid3+"/pause", nil)
	c.Check("pause", st == 200, body)
	c.Check("…paused on the phone", wait(30, func() bool { return status(gid3) == "paused" }), row(gid3))
	st, body = call("POST", "/api/download/"+gid3+"/resume", nil)
	c.Check("resume", st == 200, body)
	c.Check("…finishes", wait(180, func() bool { return status(gid3) == "complete" }), row(gid3))
	var slow []byte
	if wait(90, func() bool { return copied(gid3) }) {
		slow = copyOf("slow")
	}
	c.Check("resumed file copied back intact", bytes.Equal(slow, files["slow.bin"]), row(gid3))

	// ---- the phone away from the network: through the relay only
	flag("lan_off.flag")
	t.Log("cutting the LAN (adb forward removed)")
	// Removing the forward keeps open sockets: restarting adb closes them.
	adb("kill-server")
	adb("start-server")
	c.Check("falls back to the relay", wait(90, func() bool { return link() == "relay" }), device())
	_, _, gid4 := add(map[string]any{"url": baseURL + "/offline.bin", "filename": "relayed.bin"})
	c.Check("a download through the relay finishes", wait(90, func() bool { return status(gid4) == "complete" }), row(gid4))
	c.Check("…not copied off the LAN", !copied(gid4))

	// ---- phone off: held on the relay
	t.Log("phone off: killing the app")
	adb("shell", "am", "force-stop", androidPkg)
	c.Check("the phone goes away", wait(120, func() bool { l := link(); return l == "mailbox" || l == "offline" }), device())
	_, _, gid5 := add(map[string]any{"url": baseURL + "/small.bin", "filename": "held.bin"})
	time.Sleep(3 * time.Second)
	c.Check("held while the phone is off", status(gid5) == "waiting", row(gid5))
	t.Log("phone on again")
	adb("shell", "monkey", "-p", androidPkg, "-c", "android.intent.category.LAUNCHER", "1")
	adb("forward", "tcp:"+lanFwd, "tcp:7339")
	c.Check("delivered and finished once the phone is back", wait(180, func() bool { return status(gid5) == "complete" }), row(gid5))
	c.Check("back on the LAN", wait(90, func() bool { return link() == "lan" }), device())
	c.Check("held one copied back", wait(90, func() bool { return copied(gid5) }), row(gid5))

	// ---- unpair from the computer
	st, body = call("DELETE", "/api/remote/device/"+testkit.S(device()["id"]), nil)
	c.Check("unpairing", st == 200, body)

	// ---- pairing from the computer's QR code
	joined := func() bool { _, s := call("GET", "/api/remote/join", nil); return s["state"] == "paired" }
	joinState := func() map[string]any { _, s := call("GET", "/api/remote/join", nil); return s }
	// As the camera or Lens would hand it over (the in-app scanner calls the same joinComputer).
	openOnPhone := func(l string) { adb("shell", "am start -a android.intent.action.VIEW -d '"+l+"'") }

	time.Sleep(2 * time.Second)
	st, shown := call("POST", "/api/remote/join", nil)
	c.Check("a QR code to show, with this machine's LAN address",
		st == 200 && testkit.Truthy(shown["lan"]) && strings.HasPrefix(testkit.S(shown["svg"]), "<svg"), testkit.S(shown["link"]))
	openOnPhone(testkit.S(shown["link"]))
	c.Check("the phone pairs from it over the LAN, accepting on its own", wait(60, joined), joinState())
	c.Check("the re-paired phone shows on the LAN", wait(60, func() bool { return link() == "lan" }), device())
	_, _, gid6 := add(map[string]any{"url": baseURL + "/small.bin", "filename": "after-qr.bin"})
	c.Check("a download after pairing by QR finishes", wait(90, func() bool { return status(gid6) == "complete" }), row(gid6))

	call("DELETE", "/api/remote/device/"+testkit.S(device()["id"]), nil)
	time.Sleep(2 * time.Second)
	saved := remote.LanAddresses
	remote.LanAddresses = func() []string { return nil } // as if on another network
	defer func() { remote.LanAddresses = saved }()
	call("POST", "/api/remote/settings", map[string]any{"relay": relayPhone, "relay_token": relayToken})
	st, shown = call("POST", "/api/remote/join", nil)
	c.Check("a relay-only QR code", st == 200 && !testkit.Truthy(shown["lan"]) && testkit.Truthy(shown["relay"]), testkit.S(shown["link"]))
	openOnPhone(testkit.S(shown["link"]))
	c.Check("the phone pairs from it through the relay (pair.offer)", wait(90, joined), joinState())
	c.Check("and is reachable", wait(60, func() bool { l := link(); return l == "lan" || l == "relay" }), device())
	call("DELETE", "/api/remote/device/"+testkit.S(device()["id"]), nil)
	flag("done.flag")
}
