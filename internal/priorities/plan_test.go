package priorities

import (
	"slices"
	"testing"
)

func TestPlan(t *testing.T) {
	var files []any
	for _, i := range []string{"1", "2", "3", "4"} {
		files = append(files, map[string]any{"index": i, "length": "10", "completedLength": "0"})
	}
	levels := map[string]any{"1": int64(1), "2": int64(3), "3": int64(0), "4": int64(2)}
	is := func(want []int64, wait bool) bool {
		got, w := Plan(files, levels)
		return slices.Equal(got, want) && w == wait
	}
	if !is([]int64{2}, true) {
		t.Error("only the top tier is selected first")
	}
	files[1].(map[string]any)["completedLength"] = "10"
	if !is([]int64{2, 4}, true) {
		t.Error("the next tier joins once it is done")
	}
	files[3].(map[string]any)["completedLength"] = "10"
	if !is([]int64{1, 2, 4}, false) {
		t.Error("Normal comes last, and nothing waits after it")
	}
	if got, _ := Plan(files, levels); slices.Contains(got, 3) {
		t.Error("'Do not download' is never selected")
	}
}
