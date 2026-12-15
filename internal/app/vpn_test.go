package app_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/vpn"
)

const protonConf = `[Interface]
PrivateKey = c2VjcmV0LWtleS1mb3ItdGVzdHMtb25seS0wMDAwMDA=
Address = 10.2.0.2/32
DNS = 10.2.0.1

[Peer]
PublicKey = cHVibGljLWtleS1mb3ItdGVzdHMtb25seS0wMDAwMDA=
AllowedIPs = 0.0.0.0/0
Endpoint = 203.0.113.7:51820
`

// The front-ends' copy of the site matching: identical in both, and deciding
// every case the way the manager does.
func TestVpnSharedJS(t *testing.T) {
	c := testkit.New(t)
	root, _ := filepath.Abs("../..")
	webJS, _ := os.ReadFile(filepath.Join(root, "extension/lib/vpn-core.js"))
	barJS, _ := os.ReadFile(filepath.Join(root, "dms-plugin/lib/Vpn.js"))
	c.Check("the extension's and DankBar's copies are identical", len(webJS) > 0 && bytes.Equal(webJS, barJS))
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed: skipping the comparison")
	}
	entries := []string{"https://www.MediaFire.com/file/x", "*.example.org", "host.net:8080/p", " WWW.a.b ",
		"http://user@files.example.com:81/x", "plain"}
	urls := []string{"https://download123.mediafire.com/a.zip", "https://mediafire.com/a", "https://notmediafire.com/a",
		"http://a.b/x", "https://user:pw@dl.example.org:8443/f", "magnet:?xt=urn:btih:abc", "not a url"}
	sites := []string{"mediafire.com", "example.org", "a.b"}
	je, _ := json.Marshal(entries)
	ju, _ := json.Marshal(urls)
	js, _ := json.Marshal(sites)
	script := string(webJS) + "\nconst entries = " + string(je) + ", urls = " + string(ju) + ", sites = " + string(js) + ";\n" +
		"console.log(JSON.stringify({ sites: entries.map(vpnSiteOf), hits: urls.map((u) => vpnOnList(u, sites)), " +
		"count: vpnCountOnList(urls, sites) }));"
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Sites []string
		Hits  []bool
		Count int
	}
	_ = json.Unmarshal(out, &got)
	var wantSites []string
	for _, e := range entries {
		wantSites = append(wantSites, vpn.SiteOf(e))
	}
	var wantHits []bool
	n := 0
	for _, u := range urls {
		hit := vpn.OnList(u, sites)
		wantHits = append(wantHits, hit)
		if hit {
			n++
		}
	}
	c.Check("it reads sites the way the manager does", slices.Equal(got.Sites, wantSites), got.Sites, " vs ", wantSites)
	c.Check("and catches the same links", slices.Equal(got.Hits, wantHits) && got.Count == n, got.Hits, " vs ", wantHits)
}

func TestVpnRouting(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("s", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	folder := filepath.Join(dir, "wg-api")
	_ = os.MkdirAll(folder, 0o755)
	_ = os.WriteFile(filepath.Join(folder, "proton.conf"), []byte(protonConf), 0o600)
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := base(dir, fake, "s")
	cfg["history"] = map[string]any{"enabled": false, "file": filepath.Join(dir, "h.json")}
	// No wireproxy: these checks are about routing, and a download set to use
	// the VPN must be routed to it even while it is down.
	cfg["vpn"] = map[string]any{"enabled": false, "folder": folder, "binary": filepath.Join(dir, "no-wireproxy")}
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	optionsOf := func(name string) map[string]any {
		if d := fake.ByName(name); d != nil {
			return fake.OptionsOf(d.GID)
		}
		return map[string]any{}
	}
	has := func(opts map[string]any, k string) bool { _, ok := opts[k]; return ok }

	m.Client.Post("/api/downloads", map[string]any{"uris": []any{"http://files.example.com/off.bin"},
		"options": map[string]any{"vpn": "on"}})
	c.Check("with the VPN off in Settings, nothing is routed",
		!has(optionsOf("off.bin"), "all-proxy") && !has(optionsOf("off.bin"), "vpn"), optionsOf("off.bin"))

	st, state := m.Client.Post("/api/vpn", map[string]any{"enabled": true, "sites": []any{"https://www.mediafire.com/"}})
	c.Check("Settings turn it on and keep the site as a host", st == 200 && state["enabled"] == true &&
		testkit.Dump(state["sites"]) == `["mediafire.com"]` && testkit.Dump(state["servers"]) == `["proton.conf"]`, state)
	raw, _ := os.ReadFile(cfgPath)
	var saved map[string]any
	_ = yaml.Unmarshal(raw, &saved)
	c.Check("and it is saved to config.yaml", testkit.Dump(testkit.M(saved["vpn"])["sites"]) == `["mediafire.com"]`)

	proxy := state["proxy"]
	m.Client.Post("/api/downloads", map[string]any{"uris": []any{"https://dl7.mediafire.com/listed.zip",
		"https://other.example.org/plain.zip"}})
	m.Client.Post("/api/downloads", map[string]any{"uris": []any{"https://other.example.org/forced.zip"},
		"options": map[string]any{"vpn": "on"}})
	m.Client.Post("/api/downloads", map[string]any{"uris": []any{"https://www.mediafire.com/skipped.zip"},
		"options": map[string]any{"vpn": "off"}})
	m.Client.Post("/api/intake/add", map[string]any{"url": "https://mediafire.com/browser.zip", "cookie": "a=b"})
	c.Check("a listed site's download goes through the VPN", optionsOf("listed.zip")["all-proxy"] == proxy)
	c.Check("next to it, another site's goes direct", !has(optionsOf("plain.zip"), "all-proxy"))
	c.Check("a download set on uses it whatever its site", optionsOf("forced.zip")["all-proxy"] == proxy)
	c.Check("a download set off goes direct even from a listed site", !has(optionsOf("skipped.zip"), "all-proxy"))
	c.Check("so does a browser download from a listed site", optionsOf("browser.zip")["all-proxy"] == proxy,
		optionsOf("browser.zip"))
	torrent := base64.StdEncoding.EncodeToString([]byte("d4:infod4:name4:t.isoee"))
	st, _ = m.Client.Post("/api/downloads/file", map[string]any{"data": torrent, "kind": "torrent",
		"filename": "t.torrent", "options": map[string]any{"vpn": "on"}})
	direct, sawVpn := true, false
	fake.With(func() {
		for _, d := range fake.Downloads {
			if !slices.Contains([]string{"listed.zip", "forced.zip", "browser.zip"}, d.Name) && testkit.Truthy(d.Options["all-proxy"]) {
				direct = false
			}
			if _, ok := d.Options["vpn"]; ok {
				sawVpn = true
			}
		}
	})
	c.Check("a torrent file added with a VPN choice is added, and goes direct", st == 200 && direct, st)
	c.Check("aria2 never sees the choice itself", !sawVpn)

	plain := fake.ByName("plain.zip").GID
	st, _ = m.Client.Post("/api/download/"+plain+"/vpn", map[string]any{"on": true})
	c.Check("one download can be switched onto the VPN", st == 200 && optionsOf("plain.zip")["all-proxy"] == proxy,
		optionsOf("plain.zip"))
	st, _ = m.Client.Post("/api/download/"+plain+"/vpn", map[string]any{"on": false})
	c.Check("and back to direct", st == 200 && optionsOf("plain.zip")["all-proxy"] == "")
	listed := fake.ByName("listed.zip").GID
	c.Check("the state lists which downloads use the VPN", testkit.WaitFor(6e9, func() bool {
		return contains(m.App.Vpn.Status()["routed"], listed)
	}), m.App.Vpn.Status()["routed"])
	_, s := m.Client.Get("/api/state")
	v := testkit.M(s["vpn"])
	_, hasConnected := v["connected"]
	c.Check("and the live state carries the VPN's status", v["enabled"] == true && hasConnected)
}
