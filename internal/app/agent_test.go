package app_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/app"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
)

// A site that answers 403 to a tool carrying the browser's name gets the
// manager's own; every other site keeps the browser's.
func TestAgentFallback(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	dir := t.TempDir()
	fake, err := fakearia2.Serve("s", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	var asked atomic.Int64
	site := func(refuse func(ua string) bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked.Add(1)
			if refuse(r.UserAgent()) {
				http.Error(w, "pretending to be a browser", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", `attachment; filename="pack.zip"`)
			_, _ = w.Write([]byte("PK"))
		}))
	}
	picky := site(func(ua string) bool { return strings.HasPrefix(ua, "Mozilla/") })
	defer picky.Close()
	picky2 := site(func(ua string) bool { return strings.HasPrefix(ua, "Mozilla/") })
	defer picky2.Close()
	plain := site(func(ua string) bool { return !strings.HasPrefix(ua, "Mozilla/") })
	defer plain.Close()
	closed := site(func(string) bool { return true })
	defer closed.Close()

	cfg := base(dir, fake, "s")
	cfg["history"] = map[string]any{"enabled": false, "file": filepath.Join(dir, "h.json")}
	cfgPath := filepath.Join(dir, "config.yaml")
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	const firefox = "Mozilla/5.0 (X11; Linux x86_64; rv:162.0) Gecko/20100101 Firefox/162.0"
	add := func(url, ua string) any {
		_, out := m.Client.Post("/api/intake/add", map[string]any{"url": url, "userAgent": ua})
		gids := testkit.L(out["gids"])
		if len(gids) != 1 {
			return out
		}
		return fake.OptionsOf(testkit.S(gids[0]))["user-agent"]
	}

	_, probe := m.Client.Post("/api/intake/probe", map[string]any{"url": picky.URL + "/a.zip", "userAgent": firefox})
	c.Check("the probe gets past the refusal", i64(probe["status"]) == 200 && probe["name"] == "pack.zip" &&
		probe["error"] == nil, testkit.Dump(probe))
	before := asked.Load()
	got := add(picky.URL+"/a.zip", firefox)
	c.Check("the download then goes under the manager's name", got == app.OwnAgent, got)
	c.Check("without asking the site again", asked.Load() == before, asked.Load()-before)
	got = add(picky2.URL+"/b.zip", firefox)
	c.Check("so does one that was never probed", got == app.OwnAgent, got)
	got = add(plain.URL+"/c.zip", firefox)
	c.Check("a site that wants the browser gets the browser's", got == firefox, got)
	got = add(closed.URL+"/d.zip", firefox)
	c.Check("one that refuses both keeps the browser's", got == firefox, got)
	_, probe = m.Client.Post("/api/intake/probe", map[string]any{"url": closed.URL + "/d.zip", "userAgent": firefox})
	c.Check("and its probe says 403", i64(probe["status"]) == 403 && probe["error"] != nil, testkit.Dump(probe))
	got = add(picky.URL+"/e.zip", "TestUA/1.0")
	c.Check("a name set by hand is left alone", got == "TestUA/1.0", got)
}
