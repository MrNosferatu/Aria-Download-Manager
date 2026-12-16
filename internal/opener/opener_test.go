package opener

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAssociate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "mimeapps.list")
	types := []string{"application/x-bittorrent", "x-scheme-handler/magnet"}
	if err := Associate(path, "a.desktop", types); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	want := "[Added Associations]\napplication/x-bittorrent=a.desktop;\nx-scheme-handler/magnet=a.desktop;\n"
	if string(got) != want {
		t.Errorf("new file:\n%s", got)
	}

	_ = os.WriteFile(path, []byte("[Default Applications]\napplication/x-bittorrent=q.desktop;\n\n"+
		"[Added Associations]\napplication/x-bittorrent=q.desktop;a.desktop;\ntext/plain=e.desktop;\n\n"+
		"[Removed Associations]\nx-scheme-handler/magnet=z.desktop;\n"), 0o644)
	if err := Associate(path, "a.desktop", types); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(path)
	want = "[Default Applications]\napplication/x-bittorrent=q.desktop;\n\n" +
		"[Added Associations]\napplication/x-bittorrent=a.desktop;q.desktop;\ntext/plain=e.desktop;\n" +
		"x-scheme-handler/magnet=a.desktop;\n\n" +
		"[Removed Associations]\nx-scheme-handler/magnet=z.desktop;\n"
	if string(got) != want {
		t.Errorf("merge:\n%s", got)
	}
	_ = Associate(path, "a.desktop", types)
	again, _ := os.ReadFile(path)
	if string(again) != string(got) {
		t.Errorf("not idempotent:\n%s", again)
	}
}
