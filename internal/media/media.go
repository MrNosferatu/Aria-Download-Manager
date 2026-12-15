// Package media works out what a video stream offers (HLS master/media
// playlists, DASH MPDs, progressive files) and in what qualities. It only
// reads manifests; jobs.go fetches and muxes with ffmpeg.
package media

import (
	"encoding/xml"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Content types.
var (
	HLSTypes = map[string]bool{"application/vnd.apple.mpegurl": true, "application/x-mpegurl": true,
		"audio/mpegurl": true, "audio/x-mpegurl": true}
	DASHTypes   = map[string]bool{"application/dash+xml": true}
	DirectTypes = map[string]bool{"video/mp4": true, "video/webm": true, "video/x-matroska": true,
		"video/quicktime": true, "video/x-flv": true, "audio/mpeg": true, "audio/mp4": true,
		"audio/ogg": true, "audio/flac": true, "audio/wav": true}
)

// DashNS is the MPD namespace.
const DashNS = "urn:mpeg:dash:schema:mpd:2011"

// Variant is one downloadable rendition.
type Variant struct {
	ID, URL, Kind         string
	Width, Height         *int64
	Bandwidth             *int64
	Codecs                string
	FrameRate             *float64
	AudioURL, AudioCodecs string
	NeedsAudio            bool
	Language, Label       string
}

// Quality is what the user picks from.
func (v *Variant) Quality() string {
	if v.Height != nil && *v.Height != 0 {
		name := fmt.Sprintf("%dp", *v.Height)
		if v.FrameRate != nil && *v.FrameRate != 0 && *v.FrameRate >= 50 {
			name += strconv.FormatInt(pyx.RoundInt(*v.FrameRate), 10)
		}
		return name
	}
	if v.Bandwidth != nil && *v.Bandwidth != 0 {
		return fmt.Sprintf("%d kbps", pyx.RoundInt(float64(*v.Bandwidth)/1000))
	}
	if v.Label != "" {
		return v.Label
	}
	return "source"
}

func optInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// AsDict is the JSON shape.
func (v *Variant) AsDict() map[string]any {
	var fr any
	if v.FrameRate != nil {
		fr = *v.FrameRate
	}
	return map[string]any{
		"id": v.ID, "url": v.URL, "kind": v.Kind, "width": optInt(v.Width), "height": optInt(v.Height),
		"bandwidth": optInt(v.Bandwidth), "codecs": v.Codecs, "frameRate": fr, "audioUrl": v.AudioURL,
		"audioCodecs": v.AudioCodecs, "needsAudio": v.NeedsAudio, "language": v.Language,
		"label": v.Label, "quality": v.Quality(),
	}
}

// Probe is everything learned about one media URL.
type Probe struct {
	Kind, URL   string
	Variants    []*Variant
	Title       string
	Unsupported string
}

// AsDict is the JSON shape.
func (p *Probe) AsDict() map[string]any {
	vs := make([]any, 0, len(p.Variants))
	for _, v := range p.Variants {
		vs = append(vs, v.AsDict())
	}
	return map[string]any{"kind": p.Kind, "url": p.URL, "title": p.Title,
		"unsupported": p.Unsupported, "variants": vs}
}

func urlPath(u string) string {
	if parsed, err := url.Parse(u); err == nil {
		return parsed.Path
	}
	return ""
}

// KindFor: hls | dash | direct | unknown, content type first, URL second.
func KindFor(u, contentType string) string {
	base := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch {
	case HLSTypes[base]:
		return "hls"
	case DASHTypes[base]:
		return "dash"
	case DirectTypes[base]:
		return "direct"
	}
	path := strings.ToLower(urlPath(u))
	if strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u") {
		return "hls"
	}
	if strings.HasSuffix(path, ".mpd") {
		return "dash"
	}
	for _, ext := range []string{".mp4", ".webm", ".mkv", ".mov", ".flv", ".m4v", ".m4a", ".mp3", ".ogg", ".flac", ".wav"} {
		if strings.HasSuffix(path, ext) {
			return "direct"
		}
	}
	return "unknown"
}

// URLJoin resolves ref against base like urllib's urljoin.
func URLJoin(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

var attrRE = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)

func attrs(line string) map[string]string {
	rest := ""
	if i := strings.IndexByte(line, ':'); i >= 0 {
		rest = line[i+1:]
	}
	out := map[string]string{}
	for _, m := range attrRE.FindAllStringSubmatch(rest, -1) {
		out[m[1]] = strings.Trim(m[2], `"`)
	}
	return out
}

func parseInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n, err == nil
}

func parseFloat(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, err == nil
}

func splitLines(text string) []string {
	var out []string
	for _, ln := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if t := strings.TrimSpace(ln); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func rankSort(vs []*Variant) {
	key := func(v *Variant) (int64, int64) {
		var h, b int64
		if v.Height != nil {
			h = *v.Height
		}
		if v.Bandwidth != nil {
			b = *v.Bandwidth
		}
		return h, b
	}
	sort.SliceStable(vs, func(i, j int) bool {
		hi, bi := key(vs[i])
		hj, bj := key(vs[j])
		if hi != hj {
			return hi > hj
		}
		return bi > bj
	})
}

type audio struct {
	url, language string
	def           bool
}

// ParseHLS reads a master or media playlist.
func ParseHLS(text, u string) *Probe {
	p := &Probe{Kind: "hls", URL: u}
	lines := splitLines(text)
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "#EXTM3U") {
		p.Unsupported = "not an HLS playlist"
		return p
	}
	groups := map[string][]audio{}
	for _, line := range lines {
		if !strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			continue
		}
		a := attrs(line)
		if a["TYPE"] != "AUDIO" || a["URI"] == "" {
			continue
		}
		groups[a["GROUP-ID"]] = append(groups[a["GROUP-ID"]], audio{URLJoin(u, a["URI"]), a["LANGUAGE"], strings.ToUpper(a["DEFAULT"]) == "YES"})
	}
	index := 0
	for i, line := range lines {
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		target := ""
		for _, l := range lines[i+1:] {
			if !strings.HasPrefix(l, "#") {
				target = l
				break
			}
		}
		if target == "" {
			continue
		}
		a := attrs(line)
		v := &Variant{Kind: "hls", Codecs: a["CODECS"], Label: a["NAME"]}
		if res := a["RESOLUTION"]; res != "" {
			parts := strings.SplitN(strings.ToLower(res), "x", 2)
			if len(parts) == 2 {
				w, ok1 := parseInt(parts[0])
				h, ok2 := parseInt(parts[1])
				if ok1 && ok2 {
					v.Width, v.Height = &w, &h
				}
			}
		}
		if raw := a["FRAME-RATE"]; raw != "" {
			if f, ok := parseFloat(raw); ok {
				v.FrameRate = &f
			}
		}
		for _, key := range []string{"AVERAGE-BANDWIDTH", "BANDWIDTH"} {
			if a[key] != "" {
				if n, ok := parseInt(a[key]); ok {
					v.Bandwidth = &n
					break
				}
			}
		}
		group := groups[a["AUDIO"]]
		var chosen *audio
		for k := range group {
			if group[k].def {
				chosen = &group[k]
				break
			}
		}
		if chosen == nil && len(group) > 0 {
			chosen = &group[0]
		}
		separate := a["AUDIO"] != "" && chosen != nil
		index++
		v.ID = fmt.Sprintf("hls-%d", index)
		v.URL = URLJoin(u, target)
		if separate {
			v.AudioURL = chosen.url
		}
		v.NeedsAudio = separate
		if chosen != nil {
			v.Language = chosen.language
		}
		p.Variants = append(p.Variants, v)
	}
	if len(p.Variants) == 0 {
		media := false
		for _, ln := range lines {
			if strings.HasPrefix(ln, "#EXTINF") {
				media = true
				break
			}
		}
		if media {
			p.Variants = append(p.Variants, &Variant{ID: "hls-1", URL: u, Kind: "hls", Label: "source"})
		} else {
			p.Unsupported = "playlist lists no streams or segments"
		}
	}
	rankSort(p.Variants)
	return p
}

type node struct {
	name     xml.Name
	attr     map[string]string
	text     strings.Builder
	children []*node
}

func (n *node) get(k string) string { return n.attr[k] }

func parseXML(text string) (*node, error) {
	d := xml.NewDecoder(strings.NewReader(text))
	d.Strict = true
	var stack []*node
	var root *node
	for {
		tok, err := d.Token()
		if err != nil {
			if root != nil && len(stack) == 0 && err.Error() == "EOF" {
				return root, nil
			}
			if err.Error() == "EOF" {
				return nil, fmt.Errorf("no element found")
			}
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if root != nil && len(stack) == 0 {
				return nil, fmt.Errorf("junk after document element")
			}
			n := &node{name: t.Name, attr: map[string]string{}}
			for _, a := range t.Attr {
				if a.Name.Space == "" {
					n.attr[a.Name.Local] = a.Value
				}
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, n)
			} else {
				root = n
			}
			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text.Write(t)
			}
		}
	}
}

func isDash(n *node, local string) bool { return n.name.Space == DashNS && n.name.Local == local }

func (n *node) find(local string) *node {
	for _, c := range n.children {
		if isDash(c, local) {
			return c
		}
	}
	return nil
}

func (n *node) iter(local string, out *[]*node) {
	if isDash(n, local) {
		*out = append(*out, n)
	}
	for _, c := range n.children {
		c.iter(local, out)
	}
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ParseDASH reads an MPD; video pairs with the best audio for muxing.
func ParseDASH(text, u string) *Probe {
	p := &Probe{Kind: "dash", URL: u}
	root, err := parseXML(text)
	if err != nil {
		p.Unsupported = "unreadable MPD: " + err.Error()
		return p
	}
	if root.get("type") == "dynamic" {
		p.Unsupported = "live stream"
	}
	base := u
	if b := root.find("BaseURL"); b != nil && strings.TrimSpace(b.text.String()) != "" {
		base = URLJoin(u, strings.TrimSpace(b.text.String()))
	}
	var videos, audios []*Variant
	index := 0
	var sets []*node
	root.iter("AdaptationSet", &sets)
	for _, ad := range sets {
		kind := or(ad.get("contentType"), strings.SplitN(ad.get("mimeType"), "/", 2)[0])
		language := ad.get("lang")
		for _, rep := range ad.children {
			if !isDash(rep, "Representation") {
				continue
			}
			mime := or(rep.get("mimeType"), ad.get("mimeType"))
			if kind == "" {
				kind = strings.SplitN(mime, "/", 2)[0]
			}
			repBase := base
			if rb := rep.find("BaseURL"); rb != nil && strings.TrimSpace(rb.text.String()) != "" {
				repBase = URLJoin(base, strings.TrimSpace(rb.text.String()))
			}
			index++
			v := &Variant{ID: fmt.Sprintf("dash-%d", index), URL: repBase, Kind: "dash",
				Codecs: or(rep.get("codecs"), ad.get("codecs")), Language: language}
			raw := rep.get("bandwidth")
			if raw == "" {
				raw = "0"
			}
			if n, ok := parseInt(raw); ok && n != 0 {
				v.Bandwidth = &n
			}
			for _, name := range []string{"width", "height"} {
				if raw := or(rep.get(name), ad.get(name)); raw != "" {
					if n, ok := parseInt(raw); ok {
						if name == "width" {
							v.Width = &n
						} else {
							v.Height = &n
						}
					}
				}
			}
			if raw := or(rep.get("frameRate"), ad.get("frameRate")); raw != "" {
				v.FrameRate = ratio(raw)
			}
			if kind == "video" {
				videos = append(videos, v)
			} else {
				audios = append(audios, v)
			}
		}
	}
	var best *Variant
	var bestBW int64
	for _, a := range audios {
		var bw int64
		if a.Bandwidth != nil {
			bw = *a.Bandwidth
		}
		if best == nil || bw > bestBW {
			best, bestBW = a, bw
		}
	}
	for _, v := range videos {
		if best != nil {
			v.AudioURL, v.AudioCodecs, v.NeedsAudio = best.URL, best.Codecs, true
		}
	}
	if len(videos) > 0 {
		p.Variants = videos
	} else {
		p.Variants = audios
	}
	if len(p.Variants) == 0 && p.Unsupported == "" {
		p.Unsupported = "MPD lists no representations"
	}
	rankSort(p.Variants)
	return p
}

func ratio(value string) *float64 {
	if i := strings.IndexByte(value, '/'); i >= 0 {
		num, ok1 := parseFloat(value[:i])
		denS := value[i+1:]
		if denS == "" {
			denS = "1"
		}
		den, ok2 := parseFloat(denS)
		if !ok1 || !ok2 || den == 0 {
			return nil
		}
		f := num / den
		return &f
	}
	f, ok := parseFloat(value)
	if !ok {
		return nil
	}
	return &f
}

// ParseDirect: a progressive file is one variant.
func ParseDirect(u, contentType string) *Probe {
	return &Probe{Kind: "direct", URL: u, Variants: []*Variant{{ID: "direct-1", URL: u, Kind: "direct", Label: "source", Codecs: contentType}}}
}

// Parse dispatches on what the response turned out to be.
func Parse(text, u, contentType string) *Probe {
	switch KindFor(u, contentType) {
	case "hls":
		return ParseHLS(text, u)
	case "dash":
		return ParseDASH(text, u)
	case "direct":
		return ParseDirect(u, contentType)
	}
	head := strings.TrimLeft(text, " \t\r\n\x0b\x0c")
	if r := []rune(head); len(r) > 512 {
		head = string(r[:512])
	}
	if strings.HasPrefix(head, "#EXTM3U") {
		return ParseHLS(text, u)
	}
	if strings.Contains(head, "<MPD") || strings.Contains(head, "urn:mpeg:dash") {
		return ParseDASH(text, u)
	}
	return &Probe{Kind: "unknown", URL: u, Unsupported: "not a recognised manifest"}
}

var (
	unsafeRE = regexp.MustCompile(`[\\/:*?"<>|]+`)
	manExtRE = regexp.MustCompile(`\.(m3u8|mpd)$`)
)

// SuggestedName is a filename a person would have chosen.
func SuggestedName(u, title string, height int64) string {
	stem := unsafeRE.ReplaceAllString(strings.TrimSpace(title), "_")
	if stem == "" {
		path := urlPath(u)
		last := path[strings.LastIndex(path, "/")+1:]
		stem = manExtRE.ReplaceAllString(last, "")
		if stem == "" {
			stem = "video"
		}
	}
	if r := []rune(stem); len(r) > 120 {
		stem = string(r[:120])
	}
	stem = strings.Trim(stem, " ._-")
	if stem == "" {
		stem = "video"
	}
	if height != 0 {
		stem += fmt.Sprintf("_%dp", height)
	}
	return stem + ".mp4"
}
