package vpn

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

const proton = `[Interface]
# Key for test
PrivateKey = c2VjcmV0LWtleS1mb3ItdGVzdHMtb25seS0wMDAwMDA=
Address = 10.2.0.2/32
DNS = 10.2.0.1

[Peer]
PublicKey = cHVibGljLWtleS1mb3ItdGVzdHMtb25seS0wMDAwMDA=
AllowedIPs = 0.0.0.0/0
Endpoint = 203.0.113.7:51820
`

const fakeWireproxy = `#!/usr/bin/env python3
import http.server, os, sys
args = sys.argv[1:]
open(os.environ["FAKE_WG_LOG"], "a").write(" ".join(args) + "\n")
host, port = args[args.index("-i") + 1].rsplit(":", 1)
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        down = os.path.exists(os.environ["FAKE_WG_DOWN"])
        self.send_response(503 if down else 200); self.end_headers(); self.wfile.write(b"{}")
http.server.HTTPServer((host, int(port)), H).serve_forever()
`

func newCfg(t *testing.T, yaml string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dir)
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestChoosing(t *testing.T) {
	got := []string{SiteOf("https://www.MediaFire.com/file/x"), SiteOf("*.example.org"), SiteOf("host.net:8080/p")}
	if !reflect.DeepEqual(got, []string{"mediafire.com", "example.org", "host.net"}) {
		t.Fatal(got)
	}
	sites := []string{"mediafire.com"}
	if !OnList("https://download123.mediafire.com/a.zip", sites) || !OnList("https://mediafire.com/a.zip", sites) || OnList("https://notmediafire.com/a.zip", sites) {
		t.Fatal("on_list")
	}
	v := New(newCfg(t, "vpn:\n  enabled: false\n  sites: [mediafire.com]\n  port: 25345\n"), "/tmp", nil)
	if v.Wants("https://mediafire.com/a", "auto") || v.Wants("https://x.org/a", "on") {
		t.Fatal("master switch")
	}
	v.cfg.SetSaved("vpn", map[string]any{"enabled": true})
	if !v.Wants("https://mediafire.com/a", "auto") || v.Wants("https://x.org/a", "auto") {
		t.Fatal("list")
	}
	if !v.Wants("https://x.org/a", "on") || v.Wants("https://mediafire.com/a", "off") {
		t.Fatal("own choice")
	}
	r := v.Route([]string{"https://mediafire.com/a"}, map[string]any{"dir": "/d", "vpn": "auto"})
	if !reflect.DeepEqual(r, map[string]any{"dir": "/d", "all-proxy": "http://127.0.0.1:25345"}) {
		t.Fatal(r)
	}
	if r := v.Route([]string{"https://x.org/a"}, map[string]any{"vpn": "auto"}); len(r) != 0 {
		t.Fatal(r)
	}
	own := map[string]any{"all-proxy": "http://10.0.0.9:3128"}
	if r := v.Route([]string{"https://mediafire.com/a"}, own); !reflect.DeepEqual(r, own) {
		t.Fatal(r)
	}
	if r := v.Route([]string{"https://x.org/a"}, map[string]any{"all-proxy": "http://10.0.0.9:3128", "vpn": "on"}); r["all-proxy"] != "http://127.0.0.1:25345" {
		t.Fatal(r)
	}
	if !v.Carries(map[string]any{"all-proxy": "http://127.0.0.1:25345/"}) || v.Carries(map[string]any{"all-proxy": ""}) {
		t.Fatal("carries")
	}
}

func TestConfig(t *testing.T) {
	text := WireproxyConfig(proton+"CheckAlive = 9.9.9.9\n", 25345)
	lines := strings.Split(text, "\n")
	idx := -1
	for i, l := range lines {
		if l == "[Interface]" {
			idx = i
		}
		if l == "CheckAlive = 9.9.9.9" {
			t.Fatal("own ping kept")
		}
	}
	if idx < 0 || lines[idx+1] != "CheckAlive = 10.2.0.1" || !strings.Contains(text, "Endpoint = 203.0.113.7:51820") {
		t.Fatal(text)
	}
	if !strings.HasSuffix(strings.TrimRight(text, "\n "), "[http]\nBindAddress = 127.0.0.1:25345") {
		t.Fatal(text)
	}
	if !strings.Contains(WireproxyConfig(strings.Replace(proton, "DNS = 10.2.0.1\n", "", 1), 1), "CheckAlive = 1.1.1.1") {
		t.Fatal("no dns")
	}
}

func freePair(t *testing.T) int {
	for i := 0; i < 50; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if l2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port+1)); err == nil {
			l2.Close()
			return port
		}
	}
	t.Fatal("no ports")
	return 0
}

func waitFor(f func() bool, d time.Duration) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return f()
}

func TestProcess(t *testing.T) {
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("python3 needed for the fake wireproxy")
	}
	tmp := t.TempDir()
	folder := filepath.Join(tmp, "wireguard")
	os.MkdirAll(folder, 0o755)
	os.WriteFile(filepath.Join(folder, "proton-NL-FREE#1.conf"), []byte(proton), 0o600)
	os.WriteFile(filepath.Join(folder, "proton-JP-FREE#2.conf"), []byte(proton), 0o600)
	fake := filepath.Join(tmp, "wireproxy")
	os.WriteFile(fake, []byte(fakeWireproxy), 0o755)
	t.Setenv("FAKE_WG_LOG", filepath.Join(tmp, "wg.log"))
	t.Setenv("FAKE_WG_DOWN", filepath.Join(tmp, "down"))
	port := freePair(t)
	cfg := newCfg(t, fmt.Sprintf("vpn:\n  enabled: true\n  folder: %q\n  server: \"proton-NL-FREE#1.conf\"\n  port: %d\n  binary: %q\n", folder, port, fake))
	v := New(cfg, filepath.Join(tmp, "state"), nil)
	if !reflect.DeepEqual(v.Servers(), []string{"proton-JP-FREE#2.conf", "proton-NL-FREE#1.conf"}) {
		t.Fatal(v.Servers())
	}
	v.Start()
	if !waitFor(func() bool { return v.Status()["connected"] == true }, 10*time.Second) {
		t.Fatal("not connected", v.Status()["lastError"])
	}
	raw, _ := os.ReadFile(filepath.Join(tmp, "wg.log"))
	argv := strings.Fields(string(raw))
	conf := filepath.Join(tmp, "state", "wireproxy.conf")
	if len(argv) < 4 || argv[0] != "-s" || argv[1] != "-c" || argv[2] != conf || argv[len(argv)-1] != fmt.Sprintf("127.0.0.1:%d", port+1) {
		t.Fatal(argv)
	}
	if st, _ := os.Stat(conf); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	os.WriteFile(filepath.Join(tmp, "down"), nil, 0o600)
	if !waitFor(func() bool { return v.Status()["connected"] == false }, 10*time.Second) {
		t.Fatal("still connected")
	}
	os.Remove(filepath.Join(tmp, "down"))
	if !waitFor(func() bool { return v.Status()["connected"] == true }, 10*time.Second) {
		t.Fatal("not reconnected")
	}
	v.mu.Lock()
	done := v.procDone
	v.mu.Unlock()
	v.Stop()
	if !closed(done) {
		t.Fatal("wireproxy still running")
	}
	cfg.SetSaved("vpn", map[string]any{"binary": filepath.Join(tmp, "missing")})
	v.Start()
	if !strings.Contains(v.Status()["lastError"].(string), "pacman -S wireproxy") {
		t.Fatal(v.Status()["lastError"])
	}
}
