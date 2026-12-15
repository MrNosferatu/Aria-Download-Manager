package app

import (
	"reflect"
	"testing"
)

func TestHelpers(t *testing.T) {
	check := func(name string, ok bool, detail ...any) {
		t.Helper()
		if !ok {
			t.Errorf("FAIL %s %v", name, detail)
		}
	}
	got := CleanOptions(map[string]any{"split": int64(8), "continue": true, "dir": "  ", "x": nil})
	check("CleanOptions stringifies and drops blanks",
		reflect.DeepEqual(got, map[string]any{"split": "8", "continue": "true"}), got)
	got = CleanOptions(map[string]any{"header": []any{"A: 1", "", "B: 2"}})
	check("CleanOptions keeps header lists", reflect.DeepEqual(got, map[string]any{"header": []any{"A: 1", "B: 2"}}), got)
	got = CleanOptions(map[string]any{"--split": int64(4)})
	check("CleanOptions strips leading dashes", reflect.DeepEqual(got, map[string]any{"split": "4"}), got)
	uris := SplitURIs([]any{"a\nb", " b "}, "c")
	check("SplitURIs splits lines and dedupes", reflect.DeepEqual(uris, []string{"a", "b", "c"}), uris)
	pm := func(bf string, n int64, b int) []any { return PieceMap(bf, n, b) }
	check("PieceMap of a full bitfield is all 100", reflect.DeepEqual(pm("ff", 8, 4), []any{int64(100), int64(100), int64(100), int64(100)}), pm("ff", 8, 4))
	check("PieceMap of an empty bitfield is all 0", reflect.DeepEqual(pm("00", 8, 4), []any{int64(0), int64(0), int64(0), int64(0)}), pm("00", 8, 4))
	check("PieceMap handles a half-done bitfield", reflect.DeepEqual(pm("f0", 8, 2), []any{int64(100), int64(0)}), pm("f0", 8, 2))
	check("PieceMap tolerates no bitfield", len(pm("", 0, 256)) == 0)
}
