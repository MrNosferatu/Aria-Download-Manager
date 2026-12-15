package files

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

func names(v any) []string {
	var out []string
	for _, p := range pyx.L(v) {
		out = append(out, filepath.Base(pyx.Str(p)))
	}
	sort.Strings(out)
	return out
}

func TestDelete(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "torrent-folder")
	_ = os.Mkdir(folder, 0o755)
	_ = os.WriteFile(filepath.Join(folder, "a.bin"), make([]byte, 100), 0o644)
	_ = os.WriteFile(filepath.Join(folder, "b.bin"), make([]byte, 50), 0o644)
	_ = os.WriteFile(filepath.Join(folder, "a.bin.aria2"), []byte("ctrl"), 0o644)
	res := Delete([]string{filepath.Join(folder, "a.bin"), filepath.Join(folder, "b.bin")}, []string{root})
	if got := names(res["deleted"]); len(got) != 3 || got[0] != "a.bin" || got[1] != "a.bin.aria2" || got[2] != "b.bin" {
		t.Errorf("deletes the files and their .aria2 control files: %v", res)
	}
	if got := names(res["missing"]); len(got) != 1 || got[0] != "b.bin.aria2" {
		t.Errorf("reports a control file that was never written as missing: %v", res)
	}
	if pyx.IntOr(res["bytes"], -1) != 154 {
		t.Errorf("counts the bytes it freed: %v", res["bytes"])
	}
	if _, err := os.Stat(folder); err == nil {
		t.Error("prunes the folder a multi-file torrent emptied")
	}

	outside := t.TempDir()
	precious := filepath.Join(outside, "precious.txt")
	_ = os.WriteFile(precious, []byte("keep me"), 0o644)
	ref := Delete([]string{precious}, []string{root})
	if len(pyx.L(ref["deleted"])) != 0 || len(pyx.L(ref["refused"])) != 2 {
		t.Errorf("refuses a path outside the download roots: %v", ref)
	}
	if _, err := os.Stat(precious); err != nil {
		t.Error("and leaves that file alone")
	}
	dir := filepath.Join(root, "a-directory")
	_ = os.Mkdir(dir, 0o755)
	dres := Delete([]string{dir}, []string{root})
	if st, err := os.Stat(dir); len(pyx.L(dres["deleted"])) != 0 || err != nil || !st.IsDir() {
		t.Errorf("refuses to delete a directory: %v", dres)
	}
	if len(pyx.L(Delete(nil, nil)["deleted"])) != 0 {
		t.Error("no roots means nothing is confined away")
	}
}
