// Package finishing is what happens when a download finishes: extract an
// archive, run a command.
//
// Extraction picks the tool for the format (7z, unrar, tar, bsdtar) and
// never asks for a password. It extracts into a hidden working folder beside
// the archive, then moves the result into place: a single top-level folder as
// it is, anything else into a folder named after the archive. A split archive
// is extracted from its first part once no part is still downloading.
//
// A command runs through `sh -c` with {path} {dir} {name} {gid} filled in,
// each quoted; the same values are in its environment as ARIA_PATH,
// ARIA_DIR, ARIA_NAME, ARIA_GID.
package finishing

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// TarSuffixes are tarballs.
var TarSuffixes = []string{".tar", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.bz2", ".tbz2", ".tbz",
	".tar.zst", ".tzst", ".tar.lz", ".tar.lzma"}

// NoPassword: a wrong password on purpose, so an archive that needs one fails at once.
const NoPassword = "-paria-download-manager-no-password"

var (
	rePartRar = regexp.MustCompile(`\.part\d+\.rar$`)
	reRxx     = regexp.MustCompile(`\.r\d\d$`)
	re7z      = regexp.MustCompile(`\.7z(\.\d{3})?$`)
	reZip     = regexp.MustCompile(`\.zip(\.\d{3})?$`)
	reSplit   = regexp.MustCompile(`\.(7z|zip)\.\d{3}$`)
	rePartNum = regexp.MustCompile(`(?i)\.part(\d+)\.rar$`)
	reRxxI    = regexp.MustCompile(`(?i)\.r\d\d$`)
	reSplitI  = regexp.MustCompile(`(?i)\.(7z|zip)\.\d{3}$`)
	rePass    = regexp.MustCompile(`(?i)wrong password|encrypted|password`)
	reMissing = regexp.MustCompile(`(?i)cannot find volume|missing volume|unexpected end`)
	reFill    = regexp.MustCompile(`\{(path|dir|name|gid)\}`)
	reSafe    = regexp.MustCompile(`^[\w@%+=:,./-]+$`)
)

// ArchiveKind is "rar", "7z", "zip" or "tar" for an archive's name, else "".
func ArchiveKind(name string) string {
	low := strings.ToLower(name)
	switch {
	case rePartRar.MatchString(low) || strings.HasSuffix(low, ".rar") || reRxx.MatchString(low):
		return "rar"
	case re7z.MatchString(low):
		return "7z"
	case reZip.MatchString(low):
		return "zip"
	}
	for _, s := range TarSuffixes {
		if strings.HasSuffix(low, s) {
			return "tar"
		}
	}
	return ""
}

// StemOf is the archive's name without its archive suffixes.
func StemOf(name string) string {
	low := strings.ToLower(name)
	for _, re := range []*regexp.Regexp{rePartRar, reRxx, reSplit} {
		if loc := re.FindStringIndex(low); loc != nil {
			return name[:loc[0]]
		}
	}
	all := append(append([]string{}, TarSuffixes...), ".rar", ".7z", ".zip")
	sort.SliceStable(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	for _, s := range all {
		if strings.HasSuffix(low, s) {
			return name[:len(name)-len(s)]
		}
	}
	return name
}

// FirstPart is the part an extraction starts from.
func FirstPart(path string) string {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if m := rePartNum.FindStringSubmatchIndex(name); m != nil {
		width := m[3] - m[2]
		return filepath.Join(dir, fmt.Sprintf("%s.part%0*d.rar", name[:m[0]], width, 1))
	}
	if reRxxI.MatchString(name) {
		return filepath.Join(dir, name[:len(name)-4]+".rar")
	}
	if m := reSplitI.FindStringSubmatchIndex(name); m != nil {
		return filepath.Join(dir, name[:m[3]]+".001")
	}
	return path
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }
func isDir(p string) bool  { st, err := os.Stat(p); return err == nil && st.IsDir() }
func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// PartsOf is every part of the archive that starts at first, found beside it.
func PartsOf(first string) []string {
	stem := StemOf(filepath.Base(first))
	dir := filepath.Dir(first)
	out := []string{}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if isFile(p) && ArchiveKind(e.Name()) != "" && StemOf(e.Name()) == stem && FirstPart(p) == first {
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	if len(out) == 0 && exists(first) {
		return []string{first}
	}
	return out
}

// ArchivesIn are the archives a finished download holds, by their first parts.
func ArchivesIn(path string) []string {
	var found []string
	if isDir(path) {
		_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if err == nil && p != path && isFile(p) && ArchiveKind(d.Name()) != "" {
				found = append(found, p)
			}
			return nil
		})
		sort.Strings(found)
	} else if isFile(path) && ArchiveKind(filepath.Base(path)) != "" {
		found = []string{path}
	}
	firsts := []string{}
	seen := map[string]bool{}
	for _, p := range found {
		f := FirstPart(p)
		if !seen[f] {
			seen[f] = true
			firsts = append(firsts, f)
		}
	}
	return firsts
}

func have(name string) string {
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return p
}

// ToolArgv is how to extract archive into dest with what is installed.
func ToolArgv(archive, kind, dest string) []string {
	if kind == "rar" && have("unrar") != "" {
		return []string{have("unrar"), "x", "-o+", "-p-", "-y", archive, dest + "/"}
	}
	if kind == "tar" && have("tar") != "" {
		return []string{have("tar"), "-xf", archive, "-C", dest}
	}
	for _, s := range []string{"7z", "7za", "7zz"} {
		if p := have(s); p != "" {
			return []string{p, "x", "-y", NoPassword, "-o" + dest, archive}
		}
	}
	if p := have("bsdtar"); p != "" {
		return []string{p, "-xf", archive, "-C", dest}
	}
	if kind == "zip" && have("unzip") != "" {
		return []string{have("unzip"), "-o", "-P", "", archive, "-d", dest}
	}
	return nil
}

// Unique is path, or "name (2)", "name (3)"… if something is there.
func Unique(path string) (string, error) {
	if !exists(path) {
		return path, nil
	}
	for n := 2; n < 1000; n++ {
		c := fmt.Sprintf("%s (%d)", path, n)
		if !exists(c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("too many folders named %s", filepath.Base(path))
}

// ShellQuote is shlex.quote.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if reSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// Fill replaces {path} {dir} {name} {gid}, each shell-quoted.
func Fill(command string, values map[string]string) string {
	return reFill.ReplaceAllStringFunc(command, func(m string) string {
		return ShellQuote(values[m[1:len(m)-1]])
	})
}

// Finisher runs extracts and commands.
type Finisher struct {
	onEvent func(level, msg string, extra map[string]any)

	mu      sync.Mutex
	jobs    []map[string]any
	extract sync.Mutex
	done    map[string]bool
}

// New makes a finisher.
func New(onEvent func(level, msg string, extra map[string]any)) *Finisher {
	return &Finisher{onEvent: onEvent, done: map[string]bool{}}
}

// Busy: something is extracting or running.
func (f *Finisher) Busy() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, j := range f.jobs {
		if j["status"] == "running" {
			return true
		}
	}
	return false
}

// PublicState is the recent jobs, newest first.
func (f *Finisher) PublicState() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.jobs)
	if n > 12 {
		n = 12
	}
	out := make([]map[string]any, n)
	for i := 0; i < n; i++ {
		out[i] = pyx.CopyShallow(f.jobs[i])
	}
	return out
}

func get(m map[string]any, k string, def any) any {
	if v, ok := m[k]; ok {
		return v
	}
	return def
}

func (f *Finisher) job(dl map[string]any, action, what string) map[string]any {
	j := map[string]any{"gid": get(dl, "gid", ""), "name": get(dl, "name", ""), "action": action,
		"what": what, "status": "running", "message": "", "ts": state.Now()}
	f.mu.Lock()
	f.jobs = append([]map[string]any{j}, f.jobs...)
	if len(f.jobs) > 40 {
		f.jobs = f.jobs[:40]
	}
	f.mu.Unlock()
	return j
}

func (f *Finisher) update(j map[string]any, status, message string) {
	f.mu.Lock()
	j["status"], j["message"] = status, message
	f.mu.Unlock()
}

// RootOf is where a finished download's files are.
func RootOf(dl map[string]any) string {
	if pyx.Truthy(dl["isTorrent"]) && pyx.Truthy(dl["dir"]) && pyx.Truthy(dl["name"]) {
		folder := filepath.Join(pyx.Str(dl["dir"]), pyx.Str(dl["name"]))
		if exists(folder) {
			return folder
		}
	}
	p := pyx.StrOr(dl["path"], "")
	if !pyx.Truthy(dl["path"]) {
		p = "."
	}
	return p
}

// Extract every archive the download holds.
func (f *Finisher) Extract(ctx context.Context, dl map[string]any, deleteArchive bool, pending []string) (string, error) {
	archives := ArchivesIn(RootOf(dl))
	if len(archives) == 0 {
		return "nothing to extract", nil
	}
	notes := []string{}
	for _, first := range archives {
		note, err := f.extractOne(ctx, dl, first, deleteArchive, pending)
		if err != nil {
			return "", err
		}
		notes = append(notes, note)
	}
	return strings.Join(notes, "; "), nil
}

func (f *Finisher) extractOne(ctx context.Context, dl map[string]any, first string, deleteArchive bool, pending []string) (string, error) {
	name := filepath.Base(first)
	f.mu.Lock()
	already := f.done[first]
	f.mu.Unlock()
	if already {
		return name + " already extracted", nil
	}
	stem := StemOf(name)
	parts := PartsOf(first)
	waiting := !exists(first)
	for _, p := range parts {
		if exists(p + ".aria2") {
			waiting = true
		}
	}
	for _, n := range pending {
		if ArchiveKind(n) != "" && StemOf(n) == stem {
			waiting = true
		}
	}
	if waiting {
		return stem + ": waiting for the remaining parts", nil
	}
	kind := ArchiveKind(name)
	if kind == "" {
		kind = "zip"
	}
	dir := filepath.Dir(first)
	work := filepath.Join(dir, "."+stem+".extracting")
	argv := ToolArgv(first, kind, work)
	if argv == nil {
		return "", errors.New("no extraction tool found (install 7zip, unrar or libarchive)")
	}
	if p := have("nice"); p != "" {
		argv = append([]string{p, "-n", "10"}, argv...)
	}
	j := f.job(dl, "extract", name)
	f.extract.Lock()
	f.mu.Lock()
	f.done[first] = true
	f.mu.Unlock()
	target, err := func() (string, error) {
		_ = os.RemoveAll(work)
		if err := os.MkdirAll(work, 0o755); err != nil {
			return "", err
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			text := string(out)
			code := -1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else {
				return "", err
			}
			if rePass.MatchString(text) {
				return "", fmt.Errorf("%s is password-protected, so it was skipped", name)
			}
			if reMissing.MatchString(text) {
				return "", fmt.Errorf("%s is missing a part", name)
			}
			lines := strings.Split(strings.TrimSpace(text), "\n")
			if len(lines) > 2 {
				lines = lines[len(lines)-2:]
			}
			tail := strings.Join(lines, " ")
			if len(tail) > 200 {
				tail = tail[:200]
			}
			return "", fmt.Errorf("%s couldn’t be extracted (exit %d): %s", name, code, tail)
		}
		entries, err := os.ReadDir(work)
		if err != nil {
			return "", err
		}
		if len(entries) == 1 && entries[0].IsDir() {
			t, err := Unique(filepath.Join(dir, entries[0].Name()))
			if err != nil {
				return "", err
			}
			if err := os.Rename(filepath.Join(work, entries[0].Name()), t); err != nil {
				return "", err
			}
			return t, os.Remove(work)
		}
		t, err := Unique(filepath.Join(dir, stem))
		if err != nil {
			return "", err
		}
		return t, os.Rename(work, t)
	}()
	f.extract.Unlock()
	if err != nil {
		f.mu.Lock()
		delete(f.done, first)
		f.mu.Unlock()
		_ = os.RemoveAll(work)
		f.update(j, "error", err.Error())
		return "", err
	}
	removed := 0
	if deleteArchive {
		for _, p := range parts {
			if os.Remove(p) == nil {
				removed++
			}
		}
	}
	note := "extracted " + name + " into " + filepath.Base(target)
	if removed > 0 {
		note += ", archive deleted"
	}
	f.update(j, "done", note)
	return note, nil
}

// Run a command for a finished download.
func (f *Finisher) Run(ctx context.Context, dl map[string]any, command string) (string, error) {
	return f.RunTimeout(ctx, dl, command, time.Hour)
}

// RunTimeout is Run with a time limit.
func (f *Finisher) RunTimeout(ctx context.Context, dl map[string]any, command string, timeout time.Duration) (string, error) {
	path := RootOf(dl)
	dir := pyx.Str(dl["dir"])
	if !pyx.Truthy(dl["dir"]) {
		dir = filepath.Dir(path)
		if !strings.Contains(path, "/") {
			dir = ""
		}
	}
	name := pyx.Str(dl["name"])
	if !pyx.Truthy(dl["name"]) {
		name = filepath.Base(path)
	}
	gid := ""
	if pyx.Truthy(dl["gid"]) {
		gid = pyx.Str(dl["gid"])
	}
	values := map[string]string{"path": path, "dir": dir, "name": name, "gid": gid}
	line := Fill(command, values)
	j := f.job(dl, "run", command)
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", line)
	cmd.Env = append(os.Environ(), "ARIA_PATH="+path, "ARIA_DIR="+dir, "ARIA_NAME="+name, "ARIA_GID="+gid)
	if isDir(dir) {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 2 {
		lines = lines[len(lines)-2:]
	}
	tail := strings.Join(lines, " ")
	if len(tail) > 200 {
		tail = tail[:200]
	}
	if cctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("stopped after running for %d s", int(timeout.Seconds()))
	} else if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg := fmt.Sprintf("exit %d", ee.ExitCode())
			if tail != "" {
				msg += ": " + tail
			}
			err = errors.New(msg)
		}
	}
	if err != nil {
		f.update(j, "error", err.Error())
		return "", err
	}
	note := "done"
	if tail != "" {
		note += ": " + tail
	}
	f.update(j, "done", note)
	return note, nil
}
