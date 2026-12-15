// Package routing puts each download in a folder that matches what it is:
// archives, music, video, images and everything else, by the name before the
// download starts (a URL's filename, a .torrent's biggest file, or a magnet's
// torrent once its metadata arrives). A folder the caller chose always wins.
package routing

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/bencode"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// AutoRoute is the add option asking for sorting whatever Settings say.
const AutoRoute = "auto-route"

// Categories: every download lands in exactly one.
var Categories = []string{"archive", "music", "video", "image", "other"}

// DefaultFolders per category, under aria2's download folder.
var DefaultFolders = map[string]string{"archive": "Archives", "music": "Music", "video": "Video", "image": "Images", "other": ""}

// extOrder is DefaultExtensions' key order.
var extOrder = []string{"archive", "music", "video", "image"}

// DefaultExtensions per category.
var DefaultExtensions = map[string][]string{
	"archive": {"zip", "rar", "7z", "tar", "gz", "bz2", "xz", "zst", "tgz", "tbz2",
		"txz", "iso", "dmg", "pkg", "deb", "rpm", "apk", "cab", "lz4", "lzma"},
	"music": {"mp3", "flac", "wav", "aac", "ogg", "oga", "opus", "m4a", "wma", "aiff",
		"alac", "ape", "mid", "midi"},
	"video": {"mkv", "mp4", "avi", "mov", "wmv", "flv", "webm", "m4v", "mpg", "mpeg",
		"ts", "m2ts", "vob", "rmvb", "3gp", "ogv"},
	"image": {"jpg", "jpeg", "png", "gif", "bmp", "webp", "tiff", "tif", "svg", "heic",
		"heif", "avif", "ico", "psd", "raw", "cr2", "nef"},
}

// SplitExt is os.path.splitext's extension (with the dot), "" for none.
func SplitExt(name string) string {
	base := name
	if i := strings.LastIndex(name, "/"); i >= 0 {
		base = name[i+1:]
	}
	dot := strings.LastIndex(base, ".")
	if dot <= 0 {
		return ""
	}
	if strings.Trim(base[:dot], ".") == "" {
		return ""
	}
	return base[dot:]
}

// ExtensionOf a name, lower-case, without the dot.
func ExtensionOf(name string) string {
	return strings.ToLower(strings.TrimLeft(SplitExt(strings.TrimSpace(name)), "."))
}

// NameFromURI is the filename a URL ends in, query and escaping taken off.
func NameFromURI(uri string) string {
	text := strings.TrimSpace(uri)
	if text == "" || strings.HasPrefix(strings.ToLower(text), "magnet:") {
		return ""
	}
	var p string
	if strings.Contains(text, "://") {
		p = text
		if i := strings.Index(p, "://"); i >= 0 {
			rest := p[i+3:]
			if j := strings.IndexAny(rest, "/?#"); j >= 0 && rest[j] == '/' {
				p = rest[j:]
			} else {
				p = ""
			}
		}
		if j := strings.IndexAny(p, "?#"); j >= 0 {
			p = p[:j]
		}
	} else {
		p = strings.SplitN(text, "?", 2)[0]
	}
	base := strings.TrimRight(p, "/")
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return unquoteLoose(base)
}

// unquoteLoose is urllib's unquote: bad escapes are left as they are.
func unquoteLoose(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := url.PathUnescape(s[i : i+3]); err == nil {
				b.WriteString(v)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Router sorts downloads.
type Router struct {
	cfg     *config.Config
	rpc     *aria2.Client
	onEvent func(level, msg string, extra map[string]any)

	mu       sync.Mutex
	expected map[string]bool
}

// New wires a router.
func New(cfg *config.Config, rpc *aria2.Client, onEvent func(level, msg string, extra map[string]any)) *Router {
	return &Router{cfg: cfg, rpc: rpc, onEvent: onEvent, expected: map[string]bool{}}
}

// Enabled is routing.enabled.
func (r *Router) Enabled() bool { return r.cfg.Bool("routing.enabled", false) }

// Folders per category.
func (r *Router) Folders() map[string]any {
	saved := pyx.M(r.cfg.GetOr("routing.folders", nil))
	out := map[string]any{}
	for _, k := range Categories {
		v, ok := saved[k]
		if !ok {
			v = DefaultFolders[k]
		}
		if !pyx.Truthy(v) {
			v = ""
		}
		out[k] = pyx.Str(v)
	}
	return out
}

func cleanExt(v any) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(pyx.Str(v)), "."))
}

// Extensions per category.
func (r *Router) Extensions() map[string][]string {
	saved := pyx.M(r.cfg.GetOr("routing.extensions", nil))
	out := map[string][]string{}
	for _, k := range extOrder {
		var listed []any
		if l, ok := saved[k].([]any); ok {
			listed = l
		} else {
			for _, s := range DefaultExtensions[k] {
				listed = append(listed, s)
			}
		}
		vals := []string{}
		for _, v := range listed {
			if strings.TrimSpace(pyx.Str(v)) != "" {
				vals = append(vals, cleanExt(v))
			}
		}
		out[k] = vals
	}
	return out
}

// PublicState for the API.
func (r *Router) PublicState() map[string]any {
	return map[string]any{
		"enabled":    r.Enabled(),
		"folders":    r.Folders(),
		"extensions": r.Extensions(),
		"categories": Categories,
		"defaults":   map[string]any{"folders": DefaultFolders, "extensions": DefaultExtensions},
		"base":       r.BaseDir(),
	}
}

// Save stores the settings (nil: unchanged).
func (r *Router) Save(enabled *bool, folders map[string]string, extensions map[string][]string) error {
	values := map[string]any{}
	if enabled != nil {
		values["enabled"] = *enabled
	}
	if folders != nil {
		f := map[string]any{}
		for _, k := range Categories {
			v, ok := folders[k]
			if !ok {
				v = DefaultFolders[k]
			}
			f[k] = v
		}
		values["folders"] = f
	}
	if extensions != nil {
		e := map[string]any{}
		for _, k := range extOrder {
			set := map[string]bool{}
			for _, v := range extensions[k] {
				if strings.TrimSpace(v) != "" {
					set[cleanExt(v)] = true
				}
			}
			list := make([]string, 0, len(set))
			for v := range set {
				list = append(list, v)
			}
			sort.Strings(list)
			anyList := make([]any, len(list))
			for i, v := range list {
				anyList[i] = v
			}
			e[k] = anyList
		}
		values["extensions"] = e
	}
	r.cfg.SetSaved("routing", values)
	return r.cfg.Save()
}

// BaseDir is aria2's download folder.
func (r *Router) BaseDir() string {
	if d := pyx.M(r.cfg.Get("aria2.options"))["dir"]; pyx.Truthy(d) {
		return pyx.Str(d)
	}
	return filepath.Join(config.Expand("~"), "Downloads")
}

// CategoryOf a file name.
func (r *Router) CategoryOf(name string) string {
	ext := ExtensionOf(name)
	if ext != "" {
		exts := r.Extensions()
		for _, cat := range extOrder {
			for _, v := range exts[cat] {
				if v == ext {
					return cat
				}
			}
		}
	}
	return "other"
}

// Forced: the add asked to be sorted whatever Settings say.
func Forced(options map[string]any) bool {
	v, ok := options[AutoRoute]
	if !ok {
		return false
	}
	return strings.ToLower(pyx.Str(v)) == "true"
}

// NeedsName: a plain link whose name tells nothing, worth asking the server.
func (r *Router) NeedsName(uri string, options map[string]any) bool {
	if pyx.Truthy(options["dir"]) || pyx.Truthy(options["out"]) || !(r.Enabled() || Forced(options)) {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(uri))
	if strings.HasPrefix(low, "magnet:") || strings.HasPrefix(low, "data:") {
		return false
	}
	return ExtensionOf(NameFromURI(uri)) == ""
}

// CategoryOfTorrent: its biggest file decides.
func (r *Router) CategoryOfTorrent(payload []byte) string {
	files := bencode.TorrentFiles(payload)
	if len(files) == 0 {
		return "other"
	}
	best := files[0]
	for _, f := range files[1:] {
		if f.Size > best.Size {
			best = f
		}
	}
	return r.CategoryOf(best.Name)
}

// FolderFor a category, under base (default: the download folder).
func (r *Router) FolderFor(category, base string) string {
	folder := pyx.Str(r.Folders()[category])
	root := base
	if root == "" {
		root = r.BaseDir()
	}
	if folder == "" {
		return root
	}
	if filepath.IsAbs(folder) {
		return folder
	}
	return filepath.Join(root, folder)
}

// Apply fills in dir for a new download, unless one was chosen already.
// torrent is base64 (or "" for none).
func (r *Router) Apply(options map[string]any, uris []string, torrent string) map[string]any {
	forced := Forced(options)
	delete(options, AutoRoute)
	if !(r.Enabled() || forced) || pyx.Truthy(options["dir"]) {
		return options
	}
	category := ""
	if torrent != "" {
		payload, err := base64.StdEncoding.DecodeString(torrent)
		if err != nil {
			payload, _ = base64.RawStdEncoding.DecodeString(strings.TrimRight(torrent, "="))
		}
		category = r.CategoryOfTorrent(payload)
	} else {
		name := ""
		if pyx.Truthy(options["out"]) {
			name = pyx.Str(options["out"])
		} else {
			for _, u := range uris {
				if n := NameFromURI(u); n != "" {
					name = n
					break
				}
			}
		}
		if name != "" {
			category = r.CategoryOf(name)
		}
	}
	if category == "" {
		return options // a magnet: nothing to go on until its metadata lands
	}
	folder := r.FolderFor(category, "")
	if folder != "" && folder != r.BaseDir() {
		options["dir"] = folder
	}
	return options
}

// Expect watches for the torrent this metadata download turns into.
func (r *Router) Expect(gid string, resume, forced bool) {
	if (r.Enabled() || forced) && gid != "" {
		r.mu.Lock()
		r.expected[gid] = resume
		r.mu.Unlock()
	}
}

// WantsPausedMetadata: should this add hold its torrent until the folder is known?
func (r *Router) WantsPausedMetadata(options map[string]any, uris []string) bool {
	if !(r.Enabled() || Forced(options)) || pyx.Truthy(options["dir"]) || pyx.Truthy(options["pause-metadata"]) {
		return false
	}
	for _, u := range uris {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(u)), "magnet:") {
			return true
		}
	}
	return false
}

// Observe places torrents whose metadata just arrived.
func (r *Router) Observe(snapshot map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range state.Rows(snapshot) {
		parent := pyx.S(row["following"])
		if parent == "" {
			continue
		}
		resume, ok := r.expected[parent]
		if !ok {
			continue
		}
		delete(r.expected, parent)
		if pyx.Truthy(row["completed"]) {
			continue // already downloading; leave it alone
		}
		go r.place(pyx.CopyShallow(row), resume)
	}
}

func (r *Router) place(row map[string]any, resume bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*r.rpc.Timeout)
	defer cancel()
	gid := pyx.Str(row["gid"])
	name := gid
	if v, ok := row["name"]; ok {
		name = pyx.Str(v)
	}
	err := func() error {
		files, err := r.rpc.Call(ctx, "aria2.getFiles", gid)
		if err != nil {
			return err
		}
		var category string
		list := pyx.L(files)
		if len(list) > 0 {
			best, bestSize := "", int64(-1)
			for _, f := range list {
				fm := pyx.M(f)
				size := pyx.IntOr(fm["length"], 0)
				if size > bestSize {
					best, bestSize = pyx.StrOr(fm["path"], ""), size
				}
			}
			category = r.CategoryOf(best)
		} else {
			category = r.CategoryOf(pyx.StrOr(row["name"], ""))
		}
		if _, err := r.rpc.ChangeOption(ctx, gid, map[string]any{"dir": r.FolderFor(category, "")}); err != nil {
			return err
		}
		if resume && row["status"] == "paused" {
			if _, err := r.rpc.Unpause(ctx, gid); err != nil {
				return err
			}
		}
		r.onEvent("info", fmt.Sprintf("Sorted %s into %s", name, category), map[string]any{"gid": gid})
		return nil
	}()
	if err != nil {
		r.onEvent("error", fmt.Sprintf("Could not sort %s: %s", name, err.Error()), map[string]any{"gid": gid})
		if resume {
			_, _ = r.rpc.Unpause(ctx, gid)
		}
	}
}

var _ = os.Stat
