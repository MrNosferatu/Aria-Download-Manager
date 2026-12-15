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
)

// rowPin records the exact key set of every download row, per engine and
// status, as the socket sends them: unlike shapes.json it tells a key sent as
// null from one left out. At the end of the test it compares against
// testdata/rows-<name>.json (UPDATE_SHAPES=1 rewrites it).
type rowPin struct {
	keySets map[string]map[string]bool            // group -> "k1,k2,..." seen
	types   map[string]map[string]map[string]bool // group -> key -> non-null types
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	}
	return "?"
}

// pinRows samples m's rows every 200ms for the rest of the test, then checks
// them. Call it after testkit.Start, so it stops before the manager does.
func pinRows(t *testing.T, c *testkit.T, name string, m *testkit.Manager) {
	p := &rowPin{keySets: map[string]map[string]bool{}, types: map[string]map[string]map[string]bool{}}
	stop := p.Watch(m)
	t.Cleanup(func() { stop(); p.finish(t, c, name) })
}

// add flattens nested objects (device, remote) into dotted keys.
func flatKeys(prefix string, m map[string]any, keys map[string]string) {
	for k, v := range m {
		keys[prefix+k] = jsonType(v)
		if sub, ok := v.(map[string]any); ok {
			flatKeys(prefix+k+".", sub, keys)
		}
	}
}

// Sample records the rows of the state the socket answers now.
func (p *rowPin) Sample(m *testkit.Manager) {
	st, body := m.Client.Get("/api/state")
	if st != 200 {
		return
	}
	raw, _ := json.Marshal(body["downloads"])
	var rows []map[string]any
	_ = json.Unmarshal(raw, &rows)
	for _, r := range rows {
		group := testkit.S(r["engine"]) + "/" + testkit.S(r["status"])
		keys := map[string]string{}
		flatKeys("", r, keys)
		var names []string
		for k, ty := range keys {
			names = append(names, k)
			if p.types[group] == nil {
				p.types[group] = map[string]map[string]bool{}
			}
			if p.types[group][k] == nil {
				p.types[group][k] = map[string]bool{}
			}
			if ty != "null" {
				p.types[group][k][ty] = true
			}
		}
		sort.Strings(names)
		if p.keySets[group] == nil {
			p.keySets[group] = map[string]bool{}
		}
		p.keySets[group][strings.Join(names, ",")] = true
	}
}

// Watch samples every 200ms until the returned stop is called.
func (p *rowPin) Watch(m *testkit.Manager) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			p.Sample(m)
			select {
			case <-quit:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	return func() { close(quit); <-done }
}

type rowGolden struct {
	KeySets map[string][]string          `json:"keySets"`
	Types   map[string]map[string]string `json:"types"`
}

func (p *rowPin) golden() rowGolden {
	g := rowGolden{KeySets: map[string][]string{}, Types: map[string]map[string]string{}}
	for group, sets := range p.keySets {
		for s := range sets {
			g.KeySets[group] = append(g.KeySets[group], s)
		}
		sort.Strings(g.KeySets[group])
	}
	for group, keys := range p.types {
		g.Types[group] = map[string]string{}
		for k, ts := range keys {
			var l []string
			for ty := range ts {
				l = append(l, ty)
			}
			sort.Strings(l)
			g.Types[group][k] = strings.Join(l, "|")
		}
	}
	return g
}

func (p *rowPin) finish(t *testing.T, c *testkit.T, name string) {
	if t.Failed() && len(p.keySets) == 0 {
		return
	}
	file := filepath.Join("testdata", "rows-"+name+".json")
	got := p.golden()
	if os.Getenv("UPDATE_SHAPES") == "1" {
		// Merge with what is there: timing decides which statuses a run sees.
		var old rowGolden
		if raw, err := os.ReadFile(file); err == nil {
			_ = json.Unmarshal(raw, &old)
		}
		for group, sets := range old.KeySets {
			seen := map[string]bool{}
			for _, s := range got.KeySets[group] {
				seen[s] = true
			}
			for _, s := range sets {
				if !seen[s] {
					got.KeySets[group] = append(got.KeySets[group], s)
				}
			}
			sort.Strings(got.KeySets[group])
		}
		for group, keys := range old.Types {
			if got.Types[group] == nil {
				got.Types[group] = map[string]string{}
			}
			for k, ty := range keys {
				merged := map[string]bool{}
				for _, x := range strings.Split(ty+"|"+got.Types[group][k], "|") {
					if x != "" {
						merged[x] = true
					}
				}
				var l []string
				for x := range merged {
					l = append(l, x)
				}
				sort.Strings(l)
				got.Types[group][k] = strings.Join(l, "|")
			}
		}
		raw, _ := json.MarshalIndent(got, "", "  ")
		if err := os.WriteFile(file, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", file)
		return
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var want rowGolden
	_ = json.Unmarshal(raw, &want)
	c.Check(name+": some rows were sampled", len(got.KeySets) > 0)
	for group, sets := range got.KeySets {
		known := map[string]bool{}
		for _, s := range want.KeySets[group] {
			known[s] = true
		}
		for _, s := range sets {
			c.Check(name+" "+group+" rows keep their exact keys", known[s], "sent: "+s, "known: ", want.KeySets[group])
		}
		for k, ty := range got.Types[group] {
			wt := want.Types[group][k]
			for _, x := range strings.Split(ty, "|") {
				if x != "" && wt != "" && !strings.Contains("|"+wt+"|", "|"+x+"|") {
					c.Check(name+" "+group+"."+k+" keeps its type", false, "was "+wt+", now "+ty)
				}
			}
		}
	}
}
