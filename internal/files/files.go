// Package files deletes what a download left on disk, without ever deleting
// more than the download owned, and spots a web page saved in place of a file.
package files

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

// ControlFile: aria2 parks resume state next to the file as <name>.aria2.
func ControlFile(path string) string { return path + ".aria2" }

// Candidates is every path a download owns: its files plus their control files.
func Candidates(paths []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		for _, c := range []string{p, ControlFile(p)} {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// Resolve is Path.resolve(): absolute, symlinks followed as far as the path exists.
func Resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	rest := ""
	cur := abs
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			if rest == "" {
				return real
			}
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		if rest == "" {
			rest = filepath.Base(cur)
		} else {
			rest = filepath.Join(filepath.Base(cur), rest)
		}
		cur = parent
	}
}

func within(target, root string) bool {
	return target == root || strings.HasPrefix(target, strings.TrimSuffix(root, "/")+"/")
}

// Delete removes a download's files, confined to roots. Returns
// {"deleted", "missing", "refused", "bytes"}.
func Delete(paths []string, roots []string) map[string]any {
	resolved := []string{}
	for _, r := range roots {
		if r != "" {
			resolved = append(resolved, Resolve(config.Expand(r)))
		}
	}
	deleted, missing := []any{}, []any{}
	refused := []any{}
	var freed int64
	for _, raw := range Candidates(paths) {
		target := Resolve(config.Expand(raw))
		if len(resolved) > 0 {
			ok := false
			for _, root := range resolved {
				if within(target, root) {
					ok = true
				}
			}
			if !ok {
				refused = append(refused, map[string]any{"path": raw, "reason": "outside the download directory"})
				continue
			}
		}
		lst, err := os.Lstat(raw)
		if err != nil {
			missing = append(missing, raw)
			continue
		}
		isLink := lst.Mode()&os.ModeSymlink != 0
		st, statErr := os.Stat(raw)
		// Regular files and symlinks only: never recurse on a guess.
		if !isLink && (statErr != nil || !st.Mode().IsRegular()) {
			refused = append(refused, map[string]any{"path": raw, "reason": "not a regular file"})
			continue
		}
		var size int64
		if !isLink && statErr == nil {
			size = st.Size()
		}
		if err := os.Remove(raw); err != nil {
			refused = append(refused, map[string]any{"path": raw, "reason": err.Error()})
			continue
		}
		deleted = append(deleted, raw)
		freed += size
	}
	nonEmpty := []string{}
	for _, p := range paths {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	PruneEmptyDirs(nonEmpty, resolved)
	return map[string]any{"deleted": deleted, "missing": missing, "refused": refused, "bytes": freed}
}

// PruneEmptyDirs drops the empty folders a multi-file torrent leaves behind,
// never removing a root itself.
func PruneEmptyDirs(paths []string, roots []string) {
	if len(roots) == 0 {
		return
	}
	for _, raw := range paths {
		cur := filepath.Dir(Resolve(config.Expand(raw)))
		for {
			isRoot, inside := false, false
			for _, r := range roots {
				if cur == r {
					isRoot = true
				}
				if cur != r && within(cur, r) {
					inside = true
				}
			}
			if isRoot || !inside {
				break
			}
			entries, err := os.ReadDir(cur)
			if err != nil || len(entries) > 0 {
				break
			}
			if os.Remove(cur) != nil {
				break
			}
			cur = filepath.Dir(cur)
		}
	}
}

// PageExtensions: names under which a web page is the expected content.
var PageExtensions = map[string]bool{"html": true, "htm": true, "xhtml": true, "shtml": true, "php": true,
	"asp": true, "aspx": true, "jsp": true, "cgi": true, "xml": true, "svg": true, "txt": true, "json": true}

// ExpectsBinary: does this name promise something other than a web page?
func ExpectsBinary(path string) bool {
	name := filepath.Base(path)
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return false
	}
	return !PageExtensions[strings.ToLower(name[i+1:])]
}

// StartsLikeHTML: 1 if the file begins as an HTML page, 0 if not, -1 if not
// known yet (its first bytes are not written).
func StartsLikeHTML(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return -1
	}
	defer f.Close()
	head := make([]byte, 1024)
	n, _ := f.Read(head)
	head = head[:n]
	if len(bytes.Trim(head, "\x00")) == 0 {
		return -1
	}
	text := bytes.ToLower(bytes.TrimLeft(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")), " \t\r\n\x0b\x0c"))
	if bytes.HasPrefix(text, []byte("<!doctype html")) || bytes.HasPrefix(text, []byte("<html")) ||
		(bytes.HasPrefix(text, []byte("<?xml")) && bytes.Contains(text, []byte("<html"))) {
		return 1
	}
	return 0
}
