package app

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/web"
)

// CleanOptions drops blanks and coerces to aria2's string / list-of-string form.
func CleanOptions(options map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range options {
		key = strings.TrimLeft(strings.TrimSpace(key), "-")
		if key == "" || value == nil {
			continue
		}
		if s, ok := value.(string); ok && strings.TrimSpace(s) == "" {
			continue
		}
		if l, ok := value.([]any); ok {
			var items []any
			for _, v := range l {
				if strings.TrimSpace(pyx.Str(v)) != "" {
					items = append(items, pyx.Stringify(v))
				}
			}
			if len(items) > 0 {
				out[key] = items
			}
			continue
		}
		out[key] = pyx.Stringify(value)
	}
	return out
}

func remoteGID(gid string) bool { return strings.HasPrefix(gid, "rm-") }

func headerDict(lines any) map[string]string {
	out := map[string]string{}
	var list []any
	switch x := lines.(type) {
	case string:
		list = []any{x}
	case []any:
		list = x
	case []string:
		for _, s := range x {
			list = append(list, s)
		}
	}
	for _, line := range list {
		name, value, _ := strings.Cut(pyx.Str(line), ":")
		if strings.TrimSpace(name) != "" && strings.TrimSpace(value) != "" {
			out[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
	}
	return out
}

func strMap(m map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = pyx.Str(v)
	}
	return out
}

func remoteHeaders(headers map[string]any, cookie, referer, userAgent *string) map[string]any {
	out := map[string]any{}
	for k, v := range headers {
		if k != "" && pyx.Truthy(v) {
			out[k] = pyx.Str(v)
		}
	}
	if cookie != nil && *cookie != "" {
		out["Cookie"] = *cookie
	}
	if referer != nil && *referer != "" {
		out["Referer"] = *referer
	}
	if userAgent != nil && *userAgent != "" {
		out["User-Agent"] = *userAgent
	}
	return out
}

// SplitURIs: every non-blank line of every source, deduplicated in order.
func SplitURIs(sources ...any) []string {
	var uris []string
	for _, src := range sources {
		if !pyx.Truthy(src) {
			continue
		}
		var cands []any
		switch x := src.(type) {
		case []any:
			cands = x
		case []string:
			for _, s := range x {
				cands = append(cands, s)
			}
		default:
			cands = []any{x}
		}
		for _, c := range cands {
			for _, line := range strings.Split(strings.ReplaceAll(pyx.Str(c), "\r", "\n"), "\n") {
				if line = strings.TrimSpace(line); line != "" {
					uris = append(uris, line)
				}
			}
		}
	}
	seen := map[string]bool{}
	out := []string{}
	for _, u := range uris {
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

var fetchable = regexp.MustCompile(`(?i)^(?:(?:https?|ftps?|sftp)://[^\s/?#]+|magnet:\?\S)`)

// Unfetchable lines: not a link aria2 can fetch.
func Unfetchable(uris []string) []string {
	var bad []string
	for _, u := range uris {
		if !fetchable.MatchString(u) {
			bad = append(bad, u)
		}
	}
	return bad
}

func runeHead(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// RefuseUnfetchable refuses the whole list over one bad line.
func RefuseUnfetchable(uris []string) error {
	bad := Unfetchable(uris)
	if len(bad) == 0 {
		return nil
	}
	var shown []string
	for _, u := range bad[:min(3, len(bad))] {
		shown = append(shown, "“"+runeHead(u, 60)+"”")
	}
	s := strings.Join(shown, ", ")
	if len(bad) > 3 {
		s += fmt.Sprintf(" and %d more", len(bad)-3)
	}
	return web.Errorf(400, "Not a link: %s. Nothing was added.", s)
}

// PieceMap downsamples aria2's hex bitfield into 0-100 per bucket.
func PieceMap(bitfield string, numPieces int64, buckets int) []any {
	out := []any{}
	if bitfield == "" || numPieces <= 0 {
		return out
	}
	var bits []int
	for _, c := range bitfield {
		n, err := strconv.ParseInt(string(c), 16, 8)
		if err != nil {
			continue
		}
		for _, s := range []uint{3, 2, 1, 0} {
			bits = append(bits, int(n>>s)&1)
		}
	}
	if int64(len(bits)) > numPieces {
		bits = bits[:numPieces]
	}
	if len(bits) == 0 {
		return out
	}
	buckets = max(1, min(buckets, len(bits)))
	size := float64(len(bits)) / float64(buckets)
	for i := 0; i < buckets; i++ {
		start := int(float64(i) * size)
		end := max(start+1, int(float64(i+1)*size))
		chunk := bits[start:min(end, len(bits))]
		sum := 0
		for _, b := range chunk {
			sum += b
		}
		out = append(out, pyx.RoundInt(float64(sum)/float64(len(chunk))*100))
	}
	return out
}

var (
	dispStar  = regexp.MustCompile(`(?i)filename\*\s*=\s*([^;]+)`)
	dispPlain = regexp.MustCompile(`(?i)filename\s*=\s*("([^"]*)"|[^;]+)`)
	rangeEnd  = regexp.MustCompile(`/(\d+)\s*$`)
)

func pyBasename(p string) string { return p[strings.LastIndex(p, "/")+1:] }

// DispositionName is the file name in a Content-Disposition header.
func DispositionName(value string) string {
	if m := dispStar.FindStringSubmatch(value); m != nil {
		raw := strings.Trim(strings.TrimSpace(m[1]), `"`)
		if i := strings.Index(raw, "''"); i >= 0 {
			raw = raw[i+2:]
		}
		return pyBasename(unquote(raw))
	}
	if m := dispPlain.FindStringSubmatchIndex(value); m != nil {
		var s string
		if m[4] >= 0 {
			s = value[m[4]:m[5]]
		} else {
			s = value[m[2]:m[3]]
		}
		return pyBasename(strings.TrimSpace(s))
	}
	return ""
}

// unquote is urllib.parse.unquote: %XX as UTF-8, bad sequences kept, "+" kept.
func unquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s)+0 && i+2 <= len(s)-1 {
			if n, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b = append(b, byte(n))
				i += 2
				continue
			}
		}
		b = append(b, s[i])
	}
	return strings.ToValidUTF8(string(b), "�")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ProbeHeaders: size, name, type and resumability from a response.
func ProbeHeaders(status int, get func(string) string) map[string]any {
	out := map[string]any{"contentType": get("Content-Type")}
	var size any
	if m := rangeEnd.FindStringSubmatch(get("Content-Range")); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		size = n
	} else if cl := get("Content-Length"); status != 206 && isDigits(cl) {
		n, _ := strconv.ParseInt(cl, 10, 64)
		size = n
	}
	out["size"] = size
	out["resumable"] = status == 206 || strings.ToLower(get("Accept-Ranges")) == "bytes"
	out["name"] = DispositionName(get("Content-Disposition"))
	return out
}

// MagnetName is a magnet link's dn.
func MagnetName(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	q := u.RawQuery
	if q == "" && u.Opaque != "" {
		if _, after, ok := strings.Cut(u.Opaque, "?"); ok {
			q = after
		}
	}
	for _, part := range strings.Split(q, "&") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || v == "" {
			continue
		}
		if k, err := url.QueryUnescape(k); err == nil && k == "dn" {
			if v, err := url.QueryUnescape(v); err == nil {
				return v
			}
		}
	}
	return ""
}
