package timeline

import (
	"path/filepath"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func rows(r ...map[string]any) map[string]any {
	out := []*state.Row{}
	for _, m := range r {
		out = append(out, state.FromMap(m))
	}
	return map[string]any{"downloads": out}
}

// sent is the rows as the API sends them.
func sent(s map[string]any) []map[string]any {
	var out []map[string]any
	for _, r := range state.Rows(s) {
		out = append(out, r.Map())
	}
	return out
}

func TestTimeline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")
	line := New(path)
	s := rows(map[string]any{"gid": "g1", "status": "active"}, map[string]any{"gid": "g2", "status": "waiting"})
	line.Observe(s)
	r := sent(s)
	added := r[0]["addedAt"]
	check(t, "rows get an added time", pyx.Truthy(added) && pyx.Truthy(r[1]["addedAt"]))
	check(t, "unfinished rows have no finished time", r[0]["finishedAt"] == nil)

	s = rows(map[string]any{"gid": "g1", "status": "complete"}, map[string]any{"gid": "g2", "status": "waiting"})
	line.Observe(s)
	r = sent(s)
	check(t, "the added time does not move", r[0]["addedAt"] == added)
	check(t, "a finished row gets a finished time", pyx.Truthy(r[0]["finishedAt"]))

	doneAt := line.entries["g1"]["finished"]
	line.Observe(rows(map[string]any{"gid": "g1", "status": "active", "total": int64(10), "completed": int64(10)}))
	line.Observe(rows(map[string]any{"gid": "g1", "status": "complete", "total": int64(10), "completed": int64(10)}))
	check(t, "seeding or re-checking keeps the finished time", line.entries["g1"]["finished"] == doneAt)
	line.Observe(rows(map[string]any{"gid": "g3", "status": "active", "total": int64(10), "completed": int64(3)}))
	line.Observe(rows(map[string]any{"gid": "g3", "status": "complete", "total": int64(10), "completed": int64(10)}))
	line.Observe(rows(map[string]any{"gid": "g3", "status": "active", "total": int64(10), "completed": int64(0)}))
	check(t, "downloading again clears it", line.entries["g3"]["finished"] == nil)
	s = rows(map[string]any{"gid": "qb-x", "status": "complete", "qbState": "uploading", "addedOn": int64(1000), "completedOn": int64(2000)})
	line.Observe(s)
	r = sent(s)
	check(t, "qBittorrent's own times are used",
		pyx.FloatOr(r[0]["addedAt"], 0) == 1000 && pyx.FloatOr(r[0]["finishedAt"], 0) == 2000, r[0])

	line.Save(true)
	again := New(path)
	s = rows(map[string]any{"gid": "g2", "status": "waiting"})
	again.Observe(s)
	r = sent(s)
	check(t, "times persist across a restart", pyx.Truthy(again.entries["g1"]["finished"]) &&
		pyx.FloatOr(r[0]["addedAt"], 0) == pyx.FloatOr(line.entries["g2"]["added"], -1))

	again.entries["g1"]["seen"] = pyx.FloatOr(again.entries["g1"]["seen"], 0) - ForgetAfter - 1
	again.Observe(s)
	_, still := again.entries["g1"]
	check(t, "long-gone gids are forgotten", !still)
}
