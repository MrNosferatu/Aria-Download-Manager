package finishing

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func TestNames(t *testing.T) {
	var kinds, stems, firsts []string
	for _, n := range []string{"a.zip", "a.7z", "a.part2.rar", "a.r01", "a.tar.zst", "a.7z.003", "a.mkv"} {
		kinds = append(kinds, ArchiveKind(n))
	}
	check(t, "archives are known by their names, parts included",
		strings.Join(kinds, ",") == "zip,7z,rar,rar,tar,7z,", kinds)
	for _, n := range []string{"Show.S01.part03.rar", "Pack.tar.gz", "Big.7z.002", "Old.r00", "x.zip"} {
		stems = append(stems, StemOf(n))
	}
	check(t, "and each one's folder is named without them", strings.Join(stems, ",") == "Show.S01,Pack,Big,Old,x", stems)
	for _, n := range []string{"S.part03.rar", "S.part01.rar", "B.7z.002", "O.r04", "z.zip"} {
		firsts = append(firsts, filepath.Base(FirstPart("/d/"+n)))
	}
	check(t, "any part leads to the one extraction starts from",
		strings.Join(firsts, ",") == "S.part01.rar,S.part01.rar,B.7z.001,O.rar,z.zip", firsts)
	filled := Fill(`mv {path} "$HOME/x" && echo {name} | awk '{print $1}'`,
		map[string]string{"path": "/d/it's a file.zip", "name": "a b"})
	check(t, "a command gets the values quoted and keeps its own braces",
		filled == `mv '/d/it'"'"'s a file.zip' "$HOME/x" && echo 'a b' | awk '{print $1}'`, filled)
}

func makeSrc(t *testing.T, tmp, name string, files map[string]string) string {
	src := filepath.Join(tmp, "src-"+name)
	for rel, text := range files {
		p := filepath.Join(src, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(text), 0o644)
	}
	return src
}

func run(t *testing.T, dir string, argv ...string) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", argv, err, out)
	}
}

func isFileAt(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }

func TestExtract(t *testing.T) {
	seven := ""
	for _, n := range []string{"7z", "7za", "7zz"} {
		if p, err := exec.LookPath(n); err == nil {
			seven = p
			break
		}
	}
	if seven == "" {
		t.Skip("7z is not installed")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	f := New(func(string, string, map[string]any) {})
	dlDir := filepath.Join(tmp, "dl")
	_ = os.MkdirAll(dlDir, 0o755)
	dl := func(p string) *state.Row {
		return &state.Row{GID: filepath.Base(p), Name: filepath.Base(p), Path: p, Dir: filepath.Dir(p)}
	}

	src := makeSrc(t, tmp, "top", map[string]string{"Album/01.flac": "a", "Album/02.flac": "b"})
	archive := filepath.Join(dlDir, "Album-2024.zip")
	run(t, src, seven, "a", "-bd", archive, "Album")
	note, _ := f.Extract(ctx, dl(archive), false, nil)
	_, err := os.Stat(filepath.Join(dlDir, "Album-2024"))
	check(t, "one top folder comes out as itself", isFileAt(filepath.Join(dlDir, "Album", "02.flac")) && err != nil, note)
	check(t, "and the archive is kept unless asked", isFileAt(archive))

	src = makeSrc(t, tmp, "loose", map[string]string{"readme.txt": "r", "bin/tool": "t"})
	archive = filepath.Join(dlDir, "Tool v2.7z")
	run(t, src, seven, "a", "-bd", archive, ".")
	_, _ = f.Extract(ctx, dl(archive), true, nil)
	check(t, "loose files go into a folder named after the archive", isFileAt(filepath.Join(dlDir, "Tool v2", "bin", "tool")))
	check(t, "deleted afterwards when asked", !isFileAt(archive))
	entries, _ := os.ReadDir(dlDir)
	dotted := false
	for _, e := range entries {
		dotted = dotted || strings.HasPrefix(e.Name(), ".")
	}
	check(t, "no working folder is left behind", !dotted)

	src = makeSrc(t, tmp, "loose2", map[string]string{"other.txt": "o"})
	archive = filepath.Join(dlDir, "Tool v2.tar.gz")
	run(t, src, "tar", "-czf", archive, "-C", src, ".")
	_, _ = f.Extract(ctx, dl(archive), false, nil)
	check(t, `a tarball with a taken name gets "(2)"`, isFileAt(filepath.Join(dlDir, "Tool v2 (2)", "other.txt")))

	src = makeSrc(t, tmp, "secret", map[string]string{"s.txt": "s"})
	archive = filepath.Join(dlDir, "secret.7z")
	run(t, src, seven, "a", "-bd", "-pHUNTER2", "-mhe=on", archive, ".")
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	_, err = f.Extract(tctx, dl(archive), false, nil)
	cancel()
	failed := ""
	if err != nil {
		failed = err.Error()
	}
	check(t, "a password-protected archive fails, saying so", strings.Contains(failed, "password"), failed)
	_, e1 := os.Stat(filepath.Join(dlDir, "secret"))
	_, e2 := os.Stat(filepath.Join(dlDir, ".secret.extracting"))
	check(t, "and is left as it was, with nothing half-extracted", isFileAt(archive) && e1 != nil && e2 != nil)
	f.mu.Lock()
	first := f.jobs[0]
	f.mu.Unlock()
	check(t, "the job list says how it went", first["status"] == "error" && strings.Contains(first["message"].(string), "password"), first)

	src = makeSrc(t, tmp, "split", map[string]string{"big.bin": strings.Repeat("x", 300_000)})
	run(t, src, seven, "a", "-bd", "-mx0", "-v100k", filepath.Join(dlDir, "Big.7z"), "big.bin")
	parts, _ := filepath.Glob(filepath.Join(dlDir, "Big.7z.*"))
	sort.Strings(parts)
	if len(parts) < 3 {
		t.Fatal("(a three-part 7z was made)", parts)
	}
	note, _ = f.Extract(ctx, dl(parts[0]), false, []string{"Big.7z.003"})
	_, err = os.Stat(filepath.Join(dlDir, "Big"))
	check(t, "a split archive waits while a part is still to come", strings.Contains(note, "waiting") && err != nil, note)
	control := parts[1] + ".aria2"
	_ = os.WriteFile(control, nil, 0o644)
	note, _ = f.Extract(ctx, dl(parts[len(parts)-1]), false, nil)
	check(t, "or while a part is still being written", strings.Contains(note, "waiting"), note)
	_ = os.Remove(control)
	note, _ = f.Extract(ctx, dl(parts[len(parts)-1]), true, nil)
	check(t, "the last part to finish sets it off, from the first part",
		isFileAt(filepath.Join(dlDir, "Big", "big.bin")) || isFileAt(filepath.Join(dlDir, "big.bin")), note)
	left, _ := filepath.Glob(filepath.Join(dlDir, "Big.7z.*"))
	check(t, "and deleting takes every part", len(left) == 0, left)
	note, _ = f.Extract(ctx, dl(parts[0]), false, nil)
	check(t, "nothing is extracted twice", note == "nothing to extract" || strings.Contains(note, "already"), note)

	folder := filepath.Join(dlDir, "Season Pack")
	_ = os.MkdirAll(folder, 0o755)
	for _, n := range []string{"e1", "e2"} {
		src = makeSrc(t, tmp, n, map[string]string{n + ".mkv": n})
		run(t, src, seven, "a", "-bd", filepath.Join(folder, n+".zip"), ".")
	}
	note, _ = f.Extract(ctx, &state.Row{GID: "t", Name: "Season Pack", Dir: dlDir,
		Path: filepath.Join(folder, "e1.zip"), IsTorrent: true}, false, nil)
	check(t, "a torrent's folder has each archive in it extracted",
		isFileAt(filepath.Join(folder, "e1", "e1.mkv")) && isFileAt(filepath.Join(folder, "e2", "e2.mkv")), note)
}

func TestRun(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	f := New(func(string, string, map[string]any) {})
	target := filepath.Join(tmp, "ran.txt")
	weird := filepath.Join(tmp, "it's $(here).iso")
	_ = os.WriteFile(weird, []byte("x"), 0o644)
	_, _ = f.Run(ctx, &state.Row{GID: "g1", Name: filepath.Base(weird), Path: weird, Dir: tmp},
		"printf '%s|%s|%s' {name} \"$ARIA_GID\" {path} > "+target)
	got, _ := os.ReadFile(target)
	check(t, "its values are filled in, quoted, and in its environment",
		string(got) == filepath.Base(weird)+"|g1|"+weird, string(got))
	_, err := f.Run(ctx, &state.Row{GID: "g2", Name: "n", Path: tmp, Dir: tmp}, "echo oops; exit 3")
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	check(t, "a failing command says how it ended", msg == "exit 3: oops", msg)
}
