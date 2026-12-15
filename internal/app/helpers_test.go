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

func TestReportedTarget(t *testing.T) {
	paths := []string{"/dl/Top/a.jpg", "/dl/Top/Sub/b.jpg"}
	refused := func(wanted string) bool { _, err := reportedTarget(wanted, paths, "/dl"); return err != nil }
	if got, _ := reportedTarget("/dl/Top/a.jpg", paths, "/dl"); got != "/dl/Top/a.jpg" {
		t.Error("a reported file opens", got)
	}
	if got, _ := reportedTarget("/dl/Top/Sub/", paths, "/dl"); got != "/dl/Top/Sub" {
		t.Error("a folder of its tree opens", got)
	}
	if !refused("/dl") {
		t.Error("the download folder itself does not")
	}
	for _, w := range []string{"/", "/dl/Other", "/dl/Top/Sub/../../etc", "/dl/To"} {
		if !refused(w) {
			t.Error("refused:", w)
		}
	}
}

func TestProbeHelpers(t *testing.T) {
	if DispositionName(`attachment; filename="Report 2026.pdf"`) != "Report 2026.pdf" ||
		DispositionName("attachment; filename*=UTF-8''na%C3%AFve.zip") != "naïve.zip" ||
		DispositionName(`attachment; filename="../../etc/passwd"`) != "passwd" {
		t.Error("Content-Disposition names")
	}
	hdr := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	ranged := ProbeHeaders(206, hdr(map[string]string{"Content-Range": "bytes 0-0/5000", "Content-Length": "1"}))
	if ranged["size"] != int64(5000) || ranged["resumable"] != true {
		t.Error("ranged probe: full size, resumable", ranged)
	}
	plain := ProbeHeaders(200, hdr(map[string]string{"Content-Length": "77"}))
	if plain["size"] != int64(77) || plain["resumable"] == true {
		t.Error("plain probe: size, not resumable", plain)
	}
}
