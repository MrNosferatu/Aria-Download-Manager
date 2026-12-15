package app_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
)

// shapeOf records every key path of a JSON value with the types seen there
// (array elements merged under "[]"; null is left out, it fits any type).
func shapeOf(v any, path string, out map[string]map[string]bool) {
	if out[path] == nil {
		out[path] = map[string]bool{}
	}
	switch x := v.(type) {
	case nil:
	case map[string]any:
		out[path]["object"] = true
		for k, e := range x {
			shapeOf(e, path+"."+k, out)
		}
	case []any:
		out[path]["array"] = true
		for _, e := range x {
			shapeOf(e, path+"[]", out)
		}
	case string:
		out[path]["string"] = true
	case float64:
		out[path]["number"] = true
	case bool:
		out[path]["bool"] = true
	}
}

func flatShape(out map[string]map[string]bool) map[string]string {
	flat := map[string]string{}
	for p, types := range out {
		var ts []string
		for t := range types {
			ts = append(ts, t)
		}
		sort.Strings(ts)
		flat[p] = strings.Join(ts, "|")
	}
	return flat
}

// TestAPIShapes pins the JSON the widget, the app and the extension read:
// every key and its type in the state, a download's detail and the log.
// UPDATE_SHAPES=1 rewrites testdata/shapes.json after an intended change.
func TestAPIShapes(t *testing.T) {
	c := testkit.New(t)
	testkit.Isolate(t)
	tmp := t.TempDir()
	fake, err := fakearia2.Serve("s", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	var errGID, doneGID, pausedGID, seedGID string
	fake.With(func() {
		e := fake.Add("broken.bin", 1<<20, -1, "error")
		e.ErrorCode, e.ErrorMessage = "3", "Resource not found"
		errGID = e.GID
		d := fake.Add("done.bin", 1<<20, -1, "complete")
		d.Completed = d.Total
		doneGID = d.GID
		pausedGID = fake.Add("paused.bin", 1<<20, -1, "paused").GID
		s := fake.Add("seed.iso", 1<<20, -1, "active")
		s.Torrent, s.Seeding, s.Completed = true, true, s.Total
		seedGID = s.GID
	})
	cfgPath := filepath.Join(tmp, "config.yaml")
	cfg := base(tmp, fake, "s")
	cfg["poll_interval"] = 0.25
	testkit.WriteConfig(t, cfgPath, cfg)
	m := testkit.Start(t, cfgPath)
	pinRows(t, c, "aria2-shapes", m)
	defer m.Stop()
	c.Must("the state lists every download", testkit.WaitFor(10*time.Second, func() bool {
		return m.Row(errGID) != nil && m.Row(doneGID) != nil && m.Row(pausedGID) != nil && m.Row(seedGID) != nil
	}))
	time.Sleep(time.Second) // speeds and ETAs measured over a few ticks

	shapes := map[string]map[string]bool{}
	get := func(name, path string) {
		st, body := m.Client.Call("GET", path, nil)
		c.Check(name+" answers", st == 200, body)
		raw, _ := json.Marshal(body)
		var v any
		_ = json.Unmarshal(raw, &v)
		shapeOf(v, name, shapes)
	}
	get("state", "/api/state")
	for _, gid := range []string{errGID, doneGID, pausedGID, seedGID} {
		get("download", "/api/download/"+gid)
	}
	get("log", "/api/log")
	got := flatShape(shapes)

	golden := filepath.Join("testdata", "shapes.json")
	if os.Getenv("UPDATE_SHAPES") == "1" {
		raw, _ := json.MarshalIndent(got, "", "  ")
		if err := os.WriteFile(golden, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d paths)", golden, len(got))
		return
	}
	raw, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	_ = json.Unmarshal(raw, &want)
	for p, wt := range want {
		gt, ok := got[p]
		switch {
		case !ok:
			c.Check("still sends "+p, false)
		case gt != wt && gt != "" && wt != "":
			c.Check(p+" keeps its type", false, "was "+wt+", now "+gt)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			c.Check("no new key "+p+" (UPDATE_SHAPES=1 if intended)", false)
		}
	}
}
