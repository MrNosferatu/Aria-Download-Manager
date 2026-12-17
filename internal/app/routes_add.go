package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/files"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/media"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/modes"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/priorities"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/qbt"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/remote"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/routing"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/vpn"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/web"
)

// ManifestLimit: anything much larger is not a manifest.
const ManifestLimit = 4 * 1024 * 1024

func (a *App) routes() {
	r := a.Router
	a.routesMeta(r)
	a.routesAdd(r)
	a.routesDownload(r)
	a.routesMore(r)
}

func gidsAny(gids []string) []any {
	out := make([]any, len(gids))
	for i, g := range gids {
		out[i] = g
	}
	return out
}

func httpClient(timeout time.Duration, proxy string) *http.Client {
	tr := &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, TLSHandshakeTimeout: timeout}
	if proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

func firstLine(err error) string {
	text := strings.TrimSpace(err.Error())
	var ue *url.Error
	if errors.As(err, &ue) {
		text = strings.TrimSpace(ue.Err.Error())
		if ue.Timeout() {
			text = "TimeoutError"
		}
	}
	if text == "" {
		text = "Error"
	}
	return strings.Split(text, "\n")[0]
}

// probeLink: a HEAD (or a one-byte ranged GET) for a link's size, name and kind.
func (a *App) probeLink(ctx context.Context, link string, headers map[string]string, seconds float64, proxy string) map[string]any {
	info := map[string]any{"ok": true, "kind": "file", "size": nil, "name": "", "contentType": "",
		"resumable": nil, "finalUrl": link}
	client := httpClient(time.Duration(seconds*float64(time.Second)), proxy)
	defer client.CloseIdleConnections()
	host, agent := linkHost(link), headers["User-Agent"]
	if refused, _ := a.agents.answer(host); refused && browserAgent(agent) {
		agent = OwnAgent
	}
	do := func(method string, extra map[string]string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, link, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if agent != "" {
			req.Header.Set("User-Agent", agent)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		return client.Do(req)
	}
	res, err := do("HEAD", nil)
	if err == nil && res.StatusCode >= 400 {
		res.Body.Close()
		res, err = do("GET", map[string]string{"Range": "bytes=0-0"})
	}
	if err == nil && browserAgent(agent) {
		if res.StatusCode < 400 {
			a.agents.note(host, false)
		} else if res.StatusCode == http.StatusForbidden {
			// Refused as a browser: ask again under the manager's own name.
			agent = OwnAgent
			if again, err2 := do("GET", map[string]string{"Range": "bytes=0-0"}); err2 == nil {
				res.Body.Close()
				res = again
				a.agents.note(host, res.StatusCode < 400)
			}
		}
	}
	if err != nil {
		text := firstLine(err)
		if r := []rune(text); len(r) > 120 {
			text = string(r[:117]) + "…"
		}
		info["error"] = text
		return info
	}
	defer res.Body.Close()
	info["status"] = int64(res.StatusCode)
	if res.StatusCode < 400 {
		for k, v := range ProbeHeaders(res.StatusCode, res.Header.Get) {
			info[k] = v
		}
		info["finalUrl"] = res.Request.URL.String()
	} else {
		info["error"] = fmt.Sprintf("the server answered %d", res.StatusCode)
	}
	return info
}

// routeByServerName sorts a link whose name says nothing by its server's name.
func (a *App) routeByServerName(ctx context.Context, uri string, options map[string]any) map[string]any {
	headers := map[string]string{}
	for _, line := range pyx.L(options["header"]) {
		k, v, _ := strings.Cut(pyx.Str(line), ":")
		if v != "" {
			headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if pyx.Truthy(options["referer"]) {
		headers["Referer"] = pyx.Str(options["referer"])
	}
	if pyx.Truthy(options["user-agent"]) {
		headers["User-Agent"] = pyx.Str(options["user-agent"])
	}
	proxy := ""
	if pyx.Truthy(options["all-proxy"]) {
		proxy = pyx.Str(options["all-proxy"])
	}
	info := a.probeLink(ctx, uri, headers, 6, proxy)
	name := pyx.StrOr(info["name"], "")
	if name == "" {
		u := strings.SplitN(pyx.StrOr(info["finalUrl"], ""), "?", 2)[0]
		name = pyBasename(u)
	}
	if routing.ExtensionOf(name) != "" {
		folder := a.Sorting.FolderFor(a.Sorting.CategoryOf(name), "")
		if folder != a.Sorting.BaseDir() {
			options = pyx.CopyShallow(options)
			options["dir"] = folder
		}
	}
	return options
}

// addToQB hands qBittorrent the torrents among uris: (its gids, the rest).
func (a *App) addToQB(ctx context.Context, uris []string, options map[string]any, paused bool,
	headers map[string]string, maybeTorrent bool, existing *[]string) ([]string, []string, error) {
	if !a.QB.Ready() {
		return nil, uris, nil
	}
	var gids, rest []string
	for _, uri := range uris {
		if qbt.IsMagnet(uri) {
			g, err := a.QB.AddMagnet(ctx, uri, pyx.CopyShallow(options), paused, existing)
			if err != nil {
				return gids, rest, err
			}
			gids = append(gids, g)
			continue
		}
		if maybeTorrent || qbt.IsTorrentURL(uri) {
			if headers == nil {
				headers = map[string]string{}
			}
			if data := qbt.FetchTorrent(ctx, uri, headers); len(data) > 0 {
				name := pyBasename(strings.SplitN(uri, "?", 2)[0])
				g, err := a.QB.AddTorrent(ctx, data, pyx.CopyShallow(options), paused, name, existing)
				if err != nil {
					return gids, rest, err
				}
				gids = append(gids, g)
				continue
			}
		}
		rest = append(rest, uri)
	}
	return gids, rest, nil
}

type phoneAdd struct {
	page, name, folder, source string
	paused                     bool
	torrentFiles               []string
}

func (a *App) toPhone(target string, uris []string, headers map[string]any, o phoneAdd) (any, error) {
	device := target
	if target == "phone" || target == "remote" {
		device = ""
	}
	var gids []string
	for _, uri := range uris {
		torrent := strings.HasPrefix(uri, "magnet:") || strings.HasSuffix(strings.SplitN(strings.ToLower(uri), "?", 2)[0], ".torrent")
		req := remote.AddRequest{Device: device, URL: uri, Headers: headers, Page: o.page, Folder: o.folder, Start: !o.paused}
		if len(uris) == 1 && !torrent {
			req.Name = o.name
		}
		if torrent {
			req.Kind = "torrent"
			if len(uris) == 1 {
				req.Files = o.torrentFiles
			}
		}
		g, err := a.Remote.Add(req)
		if err != nil {
			return nil, err
		}
		gids = append(gids, g)
	}
	a.Poller.Poke()
	first := pyBasename(strings.SplitN(uris[0], "?", 2)[0])
	if first == "" {
		first = uris[0]
	}
	msg := "Sent " + first
	if len(uris) > 1 {
		msg += fmt.Sprintf(" (+%d more)", len(uris)-1)
	}
	source := o.source
	if source == "" {
		source = "manager"
	}
	a.Event("info", msg+" to the phone", map[string]any{"gids": gidsAny(gids), "source": source})
	return map[string]any{"ok": true, "gids": gidsAny(gids), "count": int64(len(gids)), "existing": []any{}}, nil
}

// routeTarget: where a download goes ("" = this computer).
func (a *App) routeTarget(target *string) string {
	if target != nil && *target != "" {
		if *target == "local" || *target == "computer" {
			return ""
		}
		return *target
	}
	def := a.Cfg.View().Remote.SendTo
	if def == "" {
		return ""
	}
	paired := a.Remote.PairedIDs()
	if def == "phone" && len(paired) == 1 {
		return def
	}
	for _, id := range paired {
		if id == def {
			return def
		}
	}
	a.Event("warn", "Send downloads to: that phone is not paired any more; downloading here", map[string]any{"source": "manager"})
	return ""
}

type addReq struct {
	target, remoteFolder *string
	uris                 []string
	url                  *string
	options              map[string]any
	position             *int64
	paused, mirrors      bool
}

func parseAdd(req *web.Request) (*addReq, error) {
	b := web.ParseBody(req)
	r := &addReq{target: b.OptStr("target"), remoteFolder: b.OptStr("remoteFolder"), uris: b.StrList("uris", false),
		url: b.OptStr("url"), options: b.Dict("options", false), position: b.OptInt("position"),
		paused: b.Bool("paused", false), mirrors: b.Bool("mirrors", false)}
	return r, b.Err()
}

func strPtrVal(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func (a *App) addURIs(ctx context.Context, req *addReq) (any, error) {
	uris := SplitURIs(req.uris, strPtrVal(req.url))
	if len(uris) == 0 {
		return nil, web.Errorf(400, "no URI given")
	}
	if err := RefuseUnfetchable(uris); err != nil {
		return nil, err
	}
	if target := a.routeTarget(req.target); target != "" {
		options := CleanOptions(req.options)
		var ref, ua *string
		if s, ok := options["referer"].(string); ok {
			ref = &s
		}
		if s, ok := options["user-agent"].(string); ok {
			ua = &s
		}
		hd := map[string]any{}
		for k, v := range headerDict(options["header"]) {
			hd[k] = v
		}
		folder := ""
		if req.remoteFolder != nil {
			folder = *req.remoteFolder
		}
		return a.toPhone(target, uris, remoteHeaders(hd, nil, ref, ua), phoneAdd{
			page: pyx.StrOr(options["referer"], ""), name: pyx.StrOr(options["out"], ""), folder: folder, paused: req.paused})
	}
	options := CleanOptions(req.options)
	netChoice, ok := options[vpn.ChoiceKey]
	if !ok {
		netChoice = "auto"
	}
	delete(options, vpn.ChoiceKey)
	if req.paused {
		options["pause"] = "true"
	}
	qbGIDs, uris, err := a.addToQB(ctx, uris, options, req.paused, nil, false, nil)
	if err != nil {
		return nil, err
	}
	if len(uris) == 0 {
		a.Poller.Poke()
		a.Event("info", fmt.Sprintf("Queued %d torrent(s) in qBittorrent", len(qbGIDs)), map[string]any{"gids": gidsAny(qbGIDs)})
		return map[string]any{"ok": true, "gids": gidsAny(qbGIDs)}, nil
	}
	_, choosesFiles := options["pause-metadata"]
	hold := a.Sorting.WantsPausedMetadata(options, uris)
	if hold {
		options["pause-metadata"] = "true"
	}
	withNet := func() map[string]any {
		o := pyx.CopyShallow(options)
		o[vpn.ChoiceKey] = netChoice
		return o
	}
	var gids []string
	if req.mirrors {
		pos := -1
		if req.position != nil {
			pos = int(*req.position)
		}
		g, err := a.RPC.AddURI(ctx, uris, a.Vpn.Route(uris, withNet()), pos)
		if err != nil {
			return nil, err
		}
		gids = append(gids, g)
	} else {
		for i, uri := range uris {
			pos := -1
			if req.position != nil {
				pos = int(*req.position) + i
			}
			one := a.Vpn.Route([]string{uri}, withNet())
			if a.Sorting.NeedsName(uri, one) {
				one = a.routeByServerName(ctx, uri, one)
			}
			g, err := a.RPC.AddURI(ctx, []string{uri}, one, pos)
			if err != nil {
				return nil, err
			}
			gids = append(gids, g)
		}
	}
	if hold || choosesFiles {
		for _, g := range gids {
			a.Sorting.Expect(g, hold && !choosesFiles, routing.Forced(options))
		}
	}
	gids = append(qbGIDs, gids...)
	a.Poller.Poke()
	msg := fmt.Sprintf("Queued %d download(s)", len(gids))
	if req.mirrors {
		msg += " as mirrors"
	}
	a.Event("info", msg, map[string]any{"gids": gidsAny(gids)})
	return map[string]any{"ok": true, "gids": gidsAny(gids)}, nil
}

var b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/="

// DecodeB64 checks base64 (a data: URL's payload too) and returns it.
func DecodeB64(data, what string) (string, error) {
	payload := data
	if strings.HasPrefix(data, "data:") {
		if _, after, ok := strings.Cut(data, ","); ok {
			payload = after
		}
	}
	payload = strings.TrimSpace(payload)
	fail := func(msg string) (string, error) {
		return "", web.Errorf(400, "%s is not valid base64: %s", what, msg)
	}
	for _, c := range payload {
		if !strings.ContainsRune(b64Alphabet, c) {
			return fail("Only base64 data is allowed")
		}
	}
	if _, err := base64.StdEncoding.DecodeString(payload); err != nil {
		n := len(strings.TrimRight(payload, "="))
		if n%4 == 1 {
			return fail(fmt.Sprintf("Invalid base64-encoded string: number of data characters (%d) cannot be 1 more than a multiple of 4", n))
		}
		return fail("Incorrect padding")
	}
	return payload, nil
}

func (a *App) routesAdd(r *web.Router) {
	r.POST("/api/downloads", func(ctx context.Context, req *web.Request) (any, error) {
		ar, err := parseAdd(req)
		if err != nil {
			return nil, err
		}
		return a.addURIs(ctx, ar)
	})

	r.POST("/api/downloads/file", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		data := b.Str("data")
		kind := b.StrOr("kind", "torrent")
		filename := b.OptStr("filename")
		uris := b.StrList("uris", false)
		opts := b.Dict("options", false)
		position := b.OptInt("position")
		paused := b.Bool("paused", false)
		if err := b.Err(); err != nil {
			return nil, err
		}
		payload, err := DecodeB64(data, kind)
		if err != nil {
			return nil, err
		}
		options := CleanOptions(opts)
		netChoice, ok := options[vpn.ChoiceKey]
		if !ok {
			netChoice = "auto"
		}
		delete(options, vpn.ChoiceKey)
		if paused {
			options["pause"] = "true"
		}
		pos := -1
		if position != nil {
			pos = int(*position)
		}
		fname := ""
		if filename != nil {
			fname = *filename
		}
		var gids []string
		switch {
		case kind == "metalink":
			options[vpn.ChoiceKey] = netChoice
			options = a.Vpn.Route(uris, options)
			gids, err = a.RPC.AddMetalink(ctx, payload, options, pos)
		case a.QB.Ready():
			raw, _ := base64.StdEncoding.DecodeString(payload)
			var g string
			g, err = a.QB.AddTorrent(ctx, raw, options, paused, fname, nil)
			gids = []string{g}
		default:
			var g string
			g, err = a.RPC.AddTorrent(ctx, payload, uris, options, pos)
			gids = []string{g}
		}
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		a.Event("info", strings.TrimSpace("Added "+kind+" "+fname), map[string]any{"gids": gidsAny(gids)})
		return map[string]any{"ok": true, "gids": gidsAny(gids)}, nil
	})

	r.POST("/api/media/probe", func(ctx context.Context, req *web.Request) (any, error) {
		m, err := parseMedia(req, false)
		if err != nil {
			return nil, err
		}
		probe, err := a.probeMedia(ctx, m)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"ok": true}
		for k, v := range probe.AsDict() {
			out[k] = v
		}
		out["ffmpeg"] = media.FFmpegPath() != ""
		return out, nil
	})

	r.POST("/api/media/download", func(ctx context.Context, req *web.Request) (any, error) {
		m, err := parseMedia(req, true)
		if err != nil {
			return nil, err
		}
		return a.mediaDownload(ctx, m)
	})
}

type mediaReq struct {
	url                                     string
	referer, cookie, userAgent, contentType *string
	title, variantID, filename, dir         *string
	variant                                 map[string]any
	vpn                                     string
}

func parseMedia(req *web.Request, download bool) (*mediaReq, error) {
	b := web.ParseBody(req)
	m := &mediaReq{url: b.Str("url"), referer: b.OptStr("referer"), cookie: b.OptStr("cookie"),
		userAgent: b.OptStr("user_agent"), vpn: b.StrOr("vpn", "auto"), contentType: b.OptStr("content_type"),
		title: b.OptStr("title")}
	if download {
		m.variantID = b.OptStr("variant_id")
		m.variant = b.OptDict("variant")
		m.filename = b.OptStr("filename")
		m.dir = b.OptStr("dir")
	}
	return m, b.Err()
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (m *mediaReq) headers() map[string]string {
	h := map[string]string{}
	if deref(m.cookie) != "" {
		h["Cookie"] = *m.cookie
	}
	if deref(m.referer) != "" {
		h["Referer"] = *m.referer
	}
	if deref(m.userAgent) != "" {
		h["User-Agent"] = *m.userAgent
	}
	return h
}

func (a *App) mediaProxy(m *mediaReq) string {
	if a.Vpn.Wants(m.url, m.vpn) || a.Vpn.Wants(deref(m.referer), m.vpn) {
		return a.Vpn.ProxyURL()
	}
	return ""
}

func (a *App) probeMedia(ctx context.Context, m *mediaReq) (*media.Probe, error) {
	kind := media.KindFor(m.url, deref(m.contentType))
	headers := m.headers()
	proxy := a.mediaProxy(m)
	send := func(method string, timeout time.Duration) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, m.url, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return httpClient(timeout, proxy).Do(req)
	}
	if kind == "direct" {
		ct := deref(m.contentType)
		if res, err := send("HEAD", 15*time.Second); err == nil {
			if v := res.Header.Values("Content-Type"); len(v) > 0 {
				ct = v[0]
			}
			res.Body.Close()
		}
		p := media.ParseDirect(m.url, ct)
		p.Title = deref(m.title)
		return p, nil
	}
	res, err := send("GET", 25*time.Second)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) && ue.Timeout() {
			return nil, web.Errorf(504, "timed out fetching the manifest")
		}
		return nil, web.Errorf(502, "could not fetch the manifest: %s", firstLine(err))
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return nil, web.Errorf(502, "the stream host answered %d for that manifest", res.StatusCode)
	}
	ct := deref(m.contentType)
	if v := res.Header.Values("Content-Type"); len(v) > 0 {
		ct = v[0]
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, ManifestLimit))
	if err != nil {
		var ne interface{ Timeout() bool }
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, web.Errorf(504, "timed out fetching the manifest")
		}
		return nil, web.Errorf(502, "could not fetch the manifest: %s", firstLine(err))
	}
	p := media.Parse(strings.ToValidUTF8(string(body), "�"), res.Request.URL.String(), ct)
	p.Title = deref(m.title)
	return p, nil
}

func (a *App) mediaDownload(ctx context.Context, m *mediaReq) (any, error) {
	variant := m.variant
	probeTitle := deref(m.title)
	if len(variant) == 0 {
		probe, err := a.probeMedia(ctx, m)
		if err != nil {
			return nil, err
		}
		if len(probe.Variants) == 0 {
			msg := probe.Unsupported
			if msg == "" {
				msg = "nothing downloadable in that stream"
			}
			return nil, web.Errorf(422, "%s", msg)
		}
		chosen := probe.Variants[0]
		if deref(m.variantID) != "" {
			chosen = nil
			for _, v := range probe.Variants {
				if v.ID == *m.variantID {
					chosen = v
					break
				}
			}
			if chosen == nil {
				return nil, web.Errorf(404, "no variant %s in that stream", *m.variantID)
			}
		}
		variant = chosen.AsDict()
		if probeTitle == "" {
			probeTitle = probe.Title
		}
	}
	directory := deref(m.dir)
	if directory == "" {
		directory = a.Cfg.View().Aria2.Dir()
	}
	if directory == "" {
		directory = filepath.Join(homeDir(), "Downloads")
	}
	if variant["kind"] == "direct" {
		options := map[string]any{"dir": directory}
		if deref(m.filename) != "" {
			options["out"] = *m.filename
		}
		h := m.headers()
		if h["Referer"] != "" {
			options["referer"] = h["Referer"]
		}
		if h["Cookie"] != "" {
			options["header"] = []any{"Cookie: " + h["Cookie"]}
		}
		if h["User-Agent"] != "" {
			options["user-agent"] = h["User-Agent"]
		}
		if p := a.mediaProxy(m); p != "" {
			options["all-proxy"] = p
		}
		gid, err := a.RPC.AddURI(ctx, []string{pyx.Str(variant["url"])}, CleanOptions(options), -1)
		if err != nil {
			return nil, err
		}
		a.Store.SetCapturedAt(nowF())
		a.Poller.Poke()
		shown := deref(m.filename)
		if shown == "" {
			shown = pyx.Str(variant["url"])
		}
		a.Event("info", "Queued "+shown, map[string]any{"gids": []any{gid}})
		return map[string]any{"ok": true, "kind": "direct", "gids": []any{gid}}, nil
	}
	if media.FFmpegPath() == "" {
		return nil, web.Errorf(503, "ffmpeg is not installed. A segmented stream is a list of parts, "+
			"and ffmpeg is what fetches them and muxes them into one file.")
	}
	name := deref(m.filename)
	if name == "" {
		name = media.SuggestedName(m.url, probeTitle, pyx.IntOr(variant["height"], 0))
	}
	low := strings.ToLower(name)
	if !(strings.HasSuffix(low, ".mp4") || strings.HasSuffix(low, ".mkv") || strings.HasSuffix(low, ".webm") || strings.HasSuffix(low, ".m4a")) {
		name += ".mp4"
	}
	job := a.Media.Start(variant, name, directory, m.headers(), a.mediaProxy(m))
	a.Store.SetCapturedAt(nowF())
	a.Poller.Poke()
	return map[string]any{"ok": true, "kind": "stream", "job": a.Media.AsDict(job)}, nil
}

func nowF() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

// ---- per download

func (a *App) routesDownload(r *web.Router) {
	r.GET("/api/download/{gid}", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		triggers := a.Rules.TriggersFor(gid)
		if remoteGID(gid) {
			d, err := a.Remote.Detail(gid)
			if err != nil {
				return nil, err
			}
			d["triggers"] = triggers
			return d, nil
		}
		if qbt.IsGID(gid) {
			d, err := a.QB.Detail(ctx, gid)
			if err != nil {
				return nil, err
			}
			d = pyx.CopyShallow(d)
			d["triggers"] = triggers
			return d, nil
		}
		status, err := a.RPC.TellStatus(ctx, gid, aria2.DetailKeys)
		if err != nil {
			return nil, err
		}
		results, err := a.RPC.Multicall(ctx, []aria2.MC{{Method: "aria2.getFiles", Params: []any{gid}},
			{Method: "aria2.getUris", Params: []any{gid}}, {Method: "aria2.getOption", Params: []any{gid}},
			{Method: "aria2.getServers", Params: []any{gid}}})
		if err != nil {
			return nil, err
		}
		for len(results) < 4 {
			results = append(results, nil)
		}
		fileList, uris, options, servers := pyx.L(results[0]), results[1], pyx.M(results[2]), results[3]
		var peers []any
		if pyx.Truthy(status["bittorrent"]) && status["status"] == "active" {
			if p, err := a.RPC.GetPeers(ctx, gid); err == nil {
				peers = p
			} else {
				var aerr *aria2.Error
				if !errors.As(err, &aerr) {
					return nil, err
				}
			}
		}
		levels := a.Priorities.Levels(gid, fileList)
		outFiles := []any{}
		for _, f := range fileList {
			fm := pyx.CopyShallow(pyx.M(f))
			idx := pyx.Str(fm["index"])
			lv, has := levels[idx]
			if !has {
				lv = int64(priorities.Normal)
			}
			fm["priority"] = lv
			skip := has && pyx.IntOr(levels[idx], -1) == priorities.Skip
			fm["waitingForTier"] = !skip && fm["selected"] != "true"
			outFiles = append(outFiles, fm)
		}
		var held *bool
		if h := a.Priorities.DownloadOnlyFor(gid); h != nil {
			v := *h || a.DownloadOnly.Enabled()
			held = &v
		}
		opts := pyx.CopyShallow(options)
		on := false
		if held != nil {
			on = *held
		} else {
			on = modes.IsDownloadOnly(options)
		}
		opts[modes.DownloadOnlyKey] = map[bool]string{true: "true", false: "false"}[on]
		if uris == nil {
			uris = []any{}
		}
		if servers == nil {
			servers = []any{}
		}
		if peers == nil {
			peers = []any{}
		}
		if len(peers) > 60 {
			peers = peers[:60]
		}
		return map[string]any{
			"status": status, "files": outFiles, "uris": uris, "options": opts, "servers": servers,
			"peers": peers, "pieceMap": PieceMap(pyx.StrOr(status["bitfield"], ""), pyx.IntOr(orZero(status["numPieces"]), 0), 256),
			"triggers": triggers,
		}, nil
	})

	r.POST("/api/download/{gid}/pause", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		q := web.ParseQuery(req)
		force := q.Bool("force", false)
		if err := q.Err(); err != nil {
			return nil, err
		}
		var err error
		switch {
		case remoteGID(gid):
			err = a.Remote.Pause(gid)
		case qbt.IsGID(gid):
			err = a.QB.Pause(ctx, gid)
		default:
			_, err = a.RPC.Pause(ctx, gid, force)
		}
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return map[string]any{"ok": true}, nil
	})

	r.POST("/api/download/{gid}/resume", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		var err error
		switch {
		case remoteGID(gid):
			err = a.Remote.Resume(gid)
		case qbt.IsGID(gid):
			err = a.QB.Resume(ctx, gid)
		default:
			_, err = a.RPC.Unpause(ctx, gid)
		}
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return map[string]any{"ok": true}, nil
	})

	r.DELETE("/api/download/{gid}", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		q := web.ParseQuery(req)
		force := q.Bool("force", false)
		purge := q.Bool("purge", true)
		deleteFiles := q.Bool("delete_files", false)
		if err := q.Err(); err != nil {
			return nil, err
		}
		return a.removeOne(ctx, gid, force, purge, deleteFiles)
	})
}

func orZero(v any) any {
	if !pyx.Truthy(v) {
		return int64(0)
	}
	return v
}

func (a *App) removeOne(ctx context.Context, gid string, force, purge, deleteFiles bool) (any, error) {
	if remoteGID(gid) {
		if err := a.Remote.Remove(gid, deleteFiles); err != nil {
			return nil, err
		}
		a.History.Remove(gid)
		a.Poller.Poke()
		return map[string]any{"ok": true}, nil
	}
	if qbt.IsGID(gid) {
		if err := a.QB.Remove(ctx, gid, deleteFiles); err != nil {
			return nil, err
		}
		a.History.Remove(gid)
		a.Poller.Poke()
		return map[string]any{"ok": true}, nil
	}
	var removal map[string]any
	if deleteFiles {
		var err error
		if removal, err = a.stopAndDelete(ctx, gid, force, purge); err != nil {
			return nil, err
		}
		a.History.Remove(gid)
	} else if err := a.removeFromAria2(ctx, gid, force, purge); err != nil {
		return nil, err
	}
	a.Poller.Poke()
	if removal == nil {
		return map[string]any{"ok": true}, nil
	}
	if deleted := pyx.L(removal["deleted"]); len(deleted) > 0 {
		a.Event("info", fmt.Sprintf("Removed and deleted %d file(s), freeing %s bytes", len(deleted), pyx.Str(removal["bytes"])), nil)
	}
	for _, ref := range pyx.L(removal["refused"]) {
		rm := pyx.M(ref)
		a.Event("warn", fmt.Sprintf("Could not delete %s: %s", pyx.Str(rm["path"]), pyx.Str(rm["reason"])), nil)
	}
	return map[string]any{"ok": true, "files": removal}, nil
}

// ownedPaths: a download's file paths and the roots they may be deleted within.
func (a *App) ownedPaths(ctx context.Context, gid string) ([]string, []string, error) {
	var paths, roots []string
	isAria := func(err error) bool { var e *aria2.Error; return errors.As(err, &e) }
	if fl, err := a.RPC.GetFiles(ctx, gid); err == nil {
		for _, e := range fl {
			if p := pyx.StrOr(pyx.M(e)["path"], ""); p != "" {
				paths = append(paths, p)
			}
		}
	} else if !isAria(err) {
		return nil, nil, err
	}
	if st, err := a.RPC.TellStatus(ctx, gid, []string{"dir"}); err == nil {
		if d := pyx.StrOr(st["dir"], ""); d != "" {
			roots = append(roots, d)
		}
	} else if !isAria(err) {
		return nil, nil, err
	}
	if g := a.Cfg.View().Aria2.Dir(); g != "" {
		roots = append(roots, g)
	}
	return paths, roots, nil
}

func emptyRemoval() map[string]any {
	return map[string]any{"deleted": []any{}, "missing": []any{}, "refused": []any{}, "bytes": int64(0)}
}

// stopAndDelete stops a download, then deletes what it wrote.
func (a *App) stopAndDelete(ctx context.Context, gid string, force, purge bool) (map[string]any, error) {
	paths, roots, err := a.ownedPaths(ctx, gid)
	if err != nil {
		return nil, err
	}
	if err := a.removeFromAria2(ctx, gid, force, purge); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return emptyRemoval(), nil
	}
	return files.Delete(paths, roots), nil
}

func (a *App) removeFromAria2(ctx context.Context, gid string, force, purge bool) error {
	isAria := func(err error) bool { var e *aria2.Error; return errors.As(err, &e) }
	if _, err := a.RPC.Remove(ctx, gid, force); err != nil {
		if !isAria(err) {
			return err
		}
		purge = true
	}
	if purge {
		if _, err := a.RPC.RemoveResult(ctx, gid); err != nil && !isAria(err) {
			return err
		}
	}
	return nil
}
