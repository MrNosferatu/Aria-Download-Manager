package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/appstart"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/compositor"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/files"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/limits"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/modes"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/priorities"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/qbt"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/routing"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/rules"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/session"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/vpn"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/web"
)

func ok(extra map[string]any) map[string]any {
	out := map[string]any{"ok": true}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// pyRepr is repr() of a str.
func pyRepr(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func isAria2(err error) bool { var e *aria2.Error; return errors.As(err, &e) }

func notRemote(gid string) error {
	if remoteGID(gid) {
		return web.Errorf(400, "not available for a download on the phone")
	}
	return nil
}

// reportedTarget: wanted if it is one of the reported paths, or a folder of
// the download's tree (inside root and holding one of them).
func reportedTarget(wanted string, paths []string, root string) (string, error) {
	var clean []string
	for _, p := range paths {
		if p != "" {
			clean = append(clean, p)
		}
	}
	for _, p := range clean {
		if p == wanted {
			return wanted, nil
		}
	}
	folder := strings.TrimRight(wanted, "/")
	base := strings.TrimRight(root, "/")
	if folder != "" && base != "" && filepath.Clean(folder) == folder && strings.HasPrefix(folder, base+"/") {
		for _, p := range clean {
			if strings.HasPrefix(p, folder+"/") {
				return folder, nil
			}
		}
	}
	return "", web.Errorf(404, "that file is not part of this download")
}

// pyQuote is urllib.parse.quote(s, safe).
func pyQuote(s, safe string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~", c) >= 0 || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func magnetLink(infoHash, name string, trackers []string) string {
	parts := []string{"magnet:?xt=urn:btih:" + infoHash}
	if name != "" {
		parts = append(parts, "dn="+pyQuote(name, "/"))
	}
	for _, t := range trackers {
		parts = append(parts, "tr="+pyQuote(t, ""))
	}
	return strings.Join(parts, "&")
}

// enrichHistorySoon fetches finished torrents' file lists while the engines
// still have them.
func (a *App) enrichHistorySoon() {
	if len(a.History.PendingFiles()) == 0 {
		return
	}
	a.mu.Lock()
	if a.enrichScheduled {
		a.mu.Unlock()
		return
	}
	a.enrichScheduled = true
	a.mu.Unlock()
	go func() {
		defer func() { a.mu.Lock(); a.enrichScheduled = false; a.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for _, key := range a.History.PendingFiles() {
			if err := a.enrichOne(ctx, key); err != nil {
				a.History.DiscardPending(key)
			}
		}
	}()
}

func (a *App) enrichOne(ctx context.Context, key string) error {
	entry := a.History.Get(key)
	gid := pyx.StrOr(entry["gid"], "")
	if gid == "" {
		return errors.New("no gid")
	}
	url := pyx.StrOr(entry["url"], "")
	magnet := ""
	if strings.HasPrefix(url, "magnet:") {
		magnet = url
	}
	var fileList []any
	if qbt.IsGID(gid) {
		detail, err := a.QB.Detail(ctx, gid)
		if err != nil {
			return err
		}
		fileList = pyx.L(detail["files"])
		if magnet == "" && pyx.Truthy(entry["infoHash"]) {
			magnet = magnetLink(pyx.Str(entry["infoHash"]), pyx.StrOr(entry["name"], ""), nil)
		}
	} else {
		status, err := a.RPC.TellStatus(ctx, gid, []string{"bittorrent", "infoHash"})
		if err != nil {
			return err
		}
		if fileList, err = a.RPC.GetFiles(ctx, gid); err != nil {
			return err
		}
		var trackers []string
		for _, tier := range pyx.L(pyx.M(status["bittorrent"])["announceList"]) {
			for _, t := range pyx.L(tier) {
				trackers = append(trackers, pyx.Str(t))
			}
		}
		if pyx.Truthy(status["infoHash"]) && magnet == "" {
			magnet = magnetLink(pyx.Str(status["infoHash"]), pyx.StrOr(entry["name"], ""), trackers)
		}
	}
	if fileList == nil {
		fileList = []any{}
	}
	a.History.SetFiles(key, gid, fileList, magnet)
	return nil
}

func (a *App) kindArg(kind string) (string, error) {
	if kind == "" {
		kind = "all"
	}
	kind = strings.ToLower(kind)
	for _, k := range session.Kinds {
		if k == kind {
			return kind, nil
		}
	}
	return "", web.Errorf(400, "kind must be one of %s", strings.Join(session.Kinds, ", "))
}

// aria2Unfinished: aria2's running, queued and paused downloads, read now.
func (a *App) aria2Unfinished(ctx context.Context) ([]*state.Row, error) {
	res, err := a.RPC.Multicall(ctx, []aria2.MC{
		{Method: "aria2.tellActive", Params: []any{aria2.StatusKeys}},
		{Method: "aria2.tellWaiting", Params: []any{0, 1000, aria2.StatusKeys}},
	})
	if err != nil {
		return nil, err
	}
	var rows []*state.Row
	for _, part := range res {
		for _, item := range pyx.L(part) {
			rows = append(rows, state.Normalize(pyx.M(item)))
		}
	}
	return rows, nil
}

var remoteSettings = []struct {
	key    string
	isBool bool
}{{"auto_copy", true}, {"delete_after_copy", true}, {"pull_missing", true}, {"copy_dir", false}, {"folder", false}, {"send_to", false}, {"relay", false}, {"relay_token", false}}

func (a *App) remoteSettingsView() map[string]any {
	sec := a.Cfg.View().Remote.Saved
	out := map[string]any{}
	for _, s := range remoteSettings {
		out[s.key] = sec[s.key]
	}
	return out
}

func (a *App) routesMore(r *web.Router) {
	// ---- bulk and per-download settings
	r.POST("/api/downloads/bulk", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		gids := b.StrList("gids", false)
		action := b.Str("action")
		deleteFiles := b.Bool("delete_files", false)
		force := b.Bool("force", false)
		if err := b.Err(); err != nil {
			return nil, err
		}
		if action != "pause" && action != "resume" && action != "remove" {
			return nil, web.Errorf(400, "action must be pause, resume or remove")
		}
		if len(gids) == 0 {
			return nil, web.Errorf(400, "no gids given")
		}
		done := []any{}
		failed := []any{}
		total := emptyRemoval()
		var totalBytes int64
		var deleted, missing, refused []any
		for _, gid := range gids {
			err := func() error {
				switch {
				case remoteGID(gid):
					switch action {
					case "pause":
						return a.Remote.Pause(gid)
					case "resume":
						return a.Remote.Resume(gid)
					}
					if err := a.Remote.Remove(gid, deleteFiles); err != nil {
						return err
					}
					a.History.Remove(gid)
					return nil
				case qbt.IsGID(gid):
					switch action {
					case "pause":
						return a.QB.Pause(ctx, gid)
					case "resume":
						return a.QB.Resume(ctx, gid)
					}
					if err := a.QB.Remove(ctx, gid, deleteFiles); err != nil {
						return err
					}
					a.History.Remove(gid)
					return nil
				case action == "pause":
					_, err := a.RPC.Pause(ctx, gid, force)
					return err
				case action == "resume":
					_, err := a.RPC.Unpause(ctx, gid)
					return err
				case deleteFiles:
					one, err := a.stopAndDelete(ctx, gid, force, true)
					if err != nil {
						return err
					}
					deleted = append(deleted, pyx.L(one["deleted"])...)
					missing = append(missing, pyx.L(one["missing"])...)
					refused = append(refused, pyx.L(one["refused"])...)
					totalBytes += pyx.IntOr(one["bytes"], 0)
					a.History.Remove(gid)
					return nil
				}
				if err := a.removeFromAria2(ctx, gid, force, true); err != nil {
					return err
				}
				a.History.Remove(gid)
				return nil
			}()
			if err != nil {
				failed = append(failed, map[string]any{"gid": gid, "error": err.Error()})
			} else {
				done = append(done, gid)
			}
		}
		if deleted != nil {
			total["deleted"] = deleted
		}
		if missing != nil {
			total["missing"] = missing
		}
		if refused != nil {
			total["refused"] = refused
		}
		total["bytes"] = totalBytes
		a.Poller.Poke()
		verb := map[string]string{"pause": "Paused", "resume": "Resumed", "remove": "Removed"}[action]
		message := fmt.Sprintf("%s %d download(s)", verb, len(done))
		if deleteFiles && len(deleted) > 0 {
			message += fmt.Sprintf(", deleting %d file(s) (%d bytes)", len(deleted), totalBytes)
		}
		if len(failed) > 0 {
			message += fmt.Sprintf(", %d failed", len(failed))
		}
		level := "info"
		if len(failed) > 0 {
			level = "warn"
		}
		a.Event(level, message, nil)
		var filesOut any
		if deleteFiles {
			filesOut = total
		}
		return map[string]any{"ok": true, "done": done, "failed": failed, "files": filesOut, "message": message}, nil
	})

	r.POST("/api/download/{gid}/options", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		b := web.ParseBody(req)
		raw := b.Dict("options", true)
		if err := b.Err(); err != nil {
			return nil, err
		}
		if err := notRemote(gid); err != nil {
			return nil, err
		}
		options := CleanOptions(raw)
		if qbt.IsGID(gid) {
			applied, err := a.QB.SetOptions(ctx, gid, options)
			if err != nil {
				return nil, err
			}
			if len(applied) == 0 {
				return nil, web.Errorf(400, "none of those options apply to a qBittorrent torrent")
			}
			a.Poller.Poke()
			return ok(map[string]any{"applied": applied}), nil
		}
		if v, has := options[modes.DownloadOnlyKey]; has && a.Priorities.Has(gid) {
			delete(options, modes.DownloadOnlyKey)
			wanted := limits.Truthy(v)
			if err := a.Priorities.SetDownloadOnly(ctx, gid, wanted); err != nil {
				return nil, err
			}
			if wanted {
				delete(options, "max-upload-limit")
			}
			if len(options) == 0 {
				a.Poller.Poke()
				return ok(map[string]any{"applied": map[string]any{}}), nil
			}
		}
		options = a.DownloadOnly.Translate(options)
		if len(options) == 0 {
			return nil, web.Errorf(400, "no options given")
		}
		if _, err := a.RPC.ChangeOption(ctx, gid, options); err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(map[string]any{"applied": options}), nil
	})

	r.POST("/api/download/{gid}/position", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		b := web.ParseBody(req)
		pos := b.ReqInt("pos")
		how := b.StrOr("how", "POS_SET")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if how != "POS_SET" && how != "POS_CUR" && how != "POS_END" {
			return nil, web.Errorf(400, "how must be POS_SET, POS_CUR or POS_END")
		}
		if err := notRemote(gid); err != nil {
			return nil, err
		}
		var position any
		var err error
		if qbt.IsGID(gid) {
			position, err = a.QB.Move(ctx, gid, pos, how)
		} else {
			position, err = a.RPC.ChangePosition(ctx, gid, int(pos), how)
		}
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(map[string]any{"position": position}), nil
	})

	r.POST("/api/download/{gid}/select", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		b := web.ParseBody(req)
		indices := b.IntList("indices", true)
		if err := b.Err(); err != nil {
			return nil, err
		}
		if err := notRemote(gid); err != nil {
			return nil, err
		}
		parts := make([]string, len(indices))
		for i, n := range indices {
			parts[i] = strconv.FormatInt(n, 10)
		}
		value := strings.Join(parts, ",")
		if qbt.IsGID(gid) {
			if err := a.QB.Select(ctx, gid, indices); err != nil {
				return nil, err
			}
			a.Poller.Poke()
			return ok(map[string]any{"select-file": value}), nil
		}
		a.Priorities.Forget(gid)
		if _, err := a.RPC.ChangeOption(ctx, gid, map[string]any{"select-file": value}); err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(map[string]any{"select-file": value}), nil
	})

	r.POST("/api/download/{gid}/files", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		b := web.ParseBody(req)
		levels := b.IntDict("levels", true)
		if err := b.Err(); err != nil {
			return nil, err
		}
		if err := notRemote(gid); err != nil {
			return nil, err
		}
		var change map[string]any
		var err error
		if qbt.IsGID(gid) {
			change, err = a.QB.SetLevels(ctx, gid, levels)
		} else {
			status, serr := a.RPC.TellStatus(ctx, gid, []string{"status", "bittorrent"})
			if serr != nil {
				return nil, serr
			}
			if pyx.Truthy(status["bittorrent"]) && (status["status"] == "complete" || status["status"] == "removed") {
				return nil, web.Errorf(409, "aria2c cannot download more of a torrent once it has finished. "+
					"Add the torrent again to choose more files.")
			}
			change, err = a.Priorities.Set(ctx, gid, levels)
		}
		var ve *qbt.ValueError
		if errors.As(err, &ve) || errors.Is(err, priorities.ErrNothingWanted) {
			return nil, web.Errorf(400, "%s", err.Error())
		}
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(map[string]any{"changed": change}), nil
	})

	// ---- the phone
	r.GET("/api/remote", func(ctx context.Context, req *web.Request) (any, error) {
		return a.Remote.PublicState(), nil
	})
	r.GET("/api/remote/settings", func(ctx context.Context, req *web.Request) (any, error) {
		return a.remoteSettingsView(), nil
	})
	r.POST("/api/remote/settings", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		if err := b.Err(); err != nil {
			return nil, err
		}
		body := b.Raw()
		changes := map[string]any{}
		for _, s := range remoteSettings {
			v, has := body[s.key]
			if !has {
				continue
			}
			if s.isBool {
				if _, isB := v.(bool); !isB {
					return nil, web.Errorf(400, "%s must be true or false", s.key)
				}
				changes[s.key] = v
			} else {
				changes[s.key] = strings.TrimSpace(pyx.Str(v))
			}
		}
		if len(changes) == 0 {
			return nil, web.Errorf(400, "nothing to change")
		}
		a.Cfg.SetSaved("remote", changes)
		if err := a.Cfg.Save(); err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(a.remoteSettingsView()), nil
	})
	r.POST("/api/remote/pair", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		link := b.Str("link")
		if err := b.Err(); err != nil {
			return nil, err
		}
		device, err := a.Remote.Pair(link)
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(map[string]any{"device": device}), nil
	})
	r.POST("/api/remote/join", func(ctx context.Context, req *web.Request) (any, error) {
		if !a.Remote.Started() {
			return nil, web.Errorf(409, "remote downloads are off (remote.enabled)")
		}
		return a.Remote.Join.Start(), nil
	})
	r.GET("/api/remote/join", func(ctx context.Context, req *web.Request) (any, error) {
		return a.Remote.Join.Status(), nil
	})
	r.DELETE("/api/remote/join", func(ctx context.Context, req *web.Request) (any, error) {
		a.Remote.Join.Stop("cancelled")
		return a.Remote.Join.Status(), nil
	})
	r.DELETE("/api/remote/device/{device_id}", func(ctx context.Context, req *web.Request) (any, error) {
		if err := a.Remote.Unpair(req.Params["device_id"]); err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(nil), nil
	})
	r.POST("/api/download/{gid}/copy", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		if !remoteGID(gid) {
			return nil, web.Errorf(400, "only a download on the phone can be copied here")
		}
		res, err := a.Remote.Copy(gid)
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return res, nil
	})
	r.POST("/api/download/{gid}/refresh", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		b := web.ParseBody(req)
		u := b.Str("url")
		headers := b.StrDict("headers", false)
		cookie, referer, ua := b.OptStr("cookie"), b.OptStr("referer"), b.OptStr("userAgent")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if !remoteGID(gid) {
			return nil, web.Errorf(400, "only a download on the phone takes a fresh link")
		}
		hd := map[string]any{}
		for k, v := range headers {
			hd[k] = v
		}
		fresh := remoteHeaders(hd, cookie, referer, ua)
		if own := a.agentFor(ctx, []string{u}, strMap(fresh), ua, "auto"); own != ua {
			fresh["User-Agent"] = *own
		}
		if err := a.Remote.Refresh(gid, u, fresh); err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return ok(nil), nil
	})
	r.POST("/api/download/{gid}/retry", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		if remoteGID(gid) {
			if err := a.Remote.Resume(gid); err != nil {
				return nil, err
			}
			a.Poller.Poke()
			return ok(map[string]any{"detail": "asked the phone to try again"}), nil
		}
		var detail string
		var err error
		if qbt.IsGID(gid) {
			detail, err = a.QB.Retry(ctx, gid)
		} else {
			detail, err = a.Rules.Restart(ctx, gid)
		}
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		a.Event("info", fmt.Sprintf("Retry %s: %s", gid, detail), map[string]any{"gid": gid})
		return ok(map[string]any{"detail": detail}), nil
	})

	// ---- global
	r.POST("/api/global/pause-all", func(ctx context.Context, req *web.Request) (any, error) {
		q := web.ParseQuery(req)
		force := q.Bool("force", false)
		kindQ := q.Str("kind", "all")
		if err := q.Err(); err != nil {
			return nil, err
		}
		kind, err := a.kindArg(kindQ)
		if err != nil {
			return nil, err
		}
		if kind == "all" {
			if _, err := a.RPC.PauseAll(ctx, force); err != nil {
				return nil, err
			}
			if err := a.QB.PauseAll(ctx); err != nil {
				return nil, err
			}
		} else {
			rows, err := a.aria2Unfinished(ctx)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				if !session.Matches(row, kind) {
					continue
				}
				gid := row.GID
				if row.Is(state.StatusActive) || row.Is(state.StatusWaiting) || a.Session.IsHeld(gid) {
					if _, err := a.RPC.Pause(ctx, gid, force); err != nil && !isAria2(err) {
						return nil, err
					}
				}
			}
			if kind == "torrent" {
				if err := a.QB.PauseAll(ctx); err != nil {
					return nil, err
				}
			}
			a.Event("info", "Paused all "+map[bool]string{true: "torrents", false: "direct downloads"}[kind == "torrent"], nil)
		}
		a.Poller.Poke()
		return ok(map[string]any{"kind": kind}), nil
	})
	r.POST("/api/global/resume-all", func(ctx context.Context, req *web.Request) (any, error) {
		q := web.ParseQuery(req)
		kindQ := q.Str("kind", "all")
		if err := q.Err(); err != nil {
			return nil, err
		}
		kind, err := a.kindArg(kindQ)
		if err != nil {
			return nil, err
		}
		if kind == "all" {
			if _, err := a.RPC.UnpauseAll(ctx); err != nil {
				return nil, err
			}
			if err := a.QB.ResumeAll(ctx); err != nil {
				return nil, err
			}
		} else {
			rows, err := a.aria2Unfinished(ctx)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				if session.Matches(row, kind) && row.Is(state.StatusPaused) {
					if _, err := a.RPC.Unpause(ctx, row.GID); err != nil && !isAria2(err) {
						return nil, err
					}
				}
			}
			if kind == "torrent" {
				if err := a.QB.ResumeAll(ctx); err != nil {
					return nil, err
				}
			}
			a.Event("info", "Resumed all "+map[bool]string{true: "torrents", false: "direct downloads"}[kind == "torrent"], nil)
		}
		a.Poller.Poke()
		return ok(map[string]any{"kind": kind}), nil
	})

	r.GET("/api/session", func(ctx context.Context, req *web.Request) (any, error) {
		return a.Session.PublicState(), nil
	})
	r.POST("/api/session/pause", func(ctx context.Context, req *web.Request) (any, error) {
		rows, err := a.aria2Unfinished(ctx)
		if err != nil {
			return nil, err
		}
		if qrows, _, polled := a.QB.Poll(ctx); polled {
			rows = append(rows, qrows...)
		}
		held := a.Session.Pause(ctx, rows)
		a.Poller.Poke()
		out := ok(map[string]any{"held": int64(held)})
		for k, v := range a.Session.PublicState() {
			out[k] = v
		}
		return out, nil
	})
	r.POST("/api/session/resume", func(ctx context.Context, req *web.Request) (any, error) {
		started := a.Session.Resume(ctx)
		a.Poller.Poke()
		out := ok(map[string]any{"started": int64(started)})
		for k, v := range a.Session.PublicState() {
			out[k] = v
		}
		return out, nil
	})

	r.POST("/api/global/purge", func(ctx context.Context, req *web.Request) (any, error) {
		q := web.ParseQuery(req)
		historyToo := q.Bool("history", true)
		if err := q.Err(); err != nil {
			return nil, err
		}
		if _, err := a.RPC.PurgeResults(ctx); err != nil && !isAria2(err) && !isTransport(err) {
			return nil, err
		}
		torrents, err := a.QB.RemoveFinished(ctx)
		if err != nil {
			return nil, err
		}
		forgotten := 0
		if historyToo {
			forgotten = a.History.Clear()
		}
		a.Poller.Poke()
		word := "ies"
		if forgotten == 1 {
			word = "y"
		}
		a.Event("info", fmt.Sprintf("Cleared finished and failed downloads from the list (%d torrent(s), "+
			"%d history entr%s). Files on disk were kept.", torrents, forgotten, word), nil)
		return ok(map[string]any{"torrents": int64(torrents), "forgotten": int64(forgotten)}), nil
	})

	r.GET("/api/global/options", func(ctx context.Context, req *web.Request) (any, error) {
		options, err := a.RPC.GetGlobalOption(ctx)
		if err != nil {
			return nil, err
		}
		options[modes.DownloadOnlyKey] = boolStr(a.DownloadOnly.Enabled())
		if a.DownloadOnly.Enabled() {
			options["max-overall-upload-limit"] = a.DownloadOnly.ConfiguredUploadLimit()
		}
		options[limits.SlowKey] = boolStr(a.Slow.Enabled())
		options[limits.SlowLimitKey] = a.Slow.Limit()
		options[appstart.Key] = boolStr(appstart.Enabled())
		if a.Slow.Enabled() {
			options["max-overall-download-limit"] = limits.ConfiguredLimit(a.Cfg)
		}
		for k, v := range a.QB.QueueOptionsMap() {
			options[k] = v
		}
		for k, v := range torrentSettings(a.Cfg.View()) {
			options[k] = v
		}
		return options, nil
	})
	r.POST("/api/global/options", a.setGlobalOptions)

	// ---- sorting, VPN, after-all
	r.GET("/api/routing", func(ctx context.Context, req *web.Request) (any, error) {
		return a.Sorting.PublicState(), nil
	})
	r.POST("/api/routing", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		enabled := b.OptBool("enabled")
		var folders map[string]string
		if b.Any("folders") != nil {
			folders = b.StrDict("folders", false)
		}
		extensions := b.OptStrListDict("extensions")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if err := a.Sorting.Save(enabled, folders, extensions); err != nil {
			return nil, err
		}
		return ok(a.Sorting.PublicState()), nil
	})

	r.GET("/api/vpn", func(ctx context.Context, req *web.Request) (any, error) {
		return a.Vpn.Status(), nil
	})
	r.POST("/api/vpn", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		enabled := b.OptBool("enabled")
		folder := b.OptStr("folder")
		server := b.OptStr("server")
		sites := b.OptStrList("sites")
		if err := b.Err(); err != nil {
			return nil, err
		}
		before := [3]string{boolStr(a.Vpn.Enabled()), a.Vpn.Folder(), a.Vpn.Server()}
		var en any
		if enabled != nil {
			en = *enabled
		}
		if err := a.Vpn.Save(en, folder, server, sites, sites != nil); err != nil {
			return nil, err
		}
		if [3]string{boolStr(a.Vpn.Enabled()), a.Vpn.Folder(), a.Vpn.Server()} != before {
			a.Vpn.Reload()
		}
		a.Poller.Poke()
		return ok(a.Vpn.Status()), nil
	})
	r.POST("/api/download/{gid}/vpn", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		b := web.ParseBody(req)
		on := b.ReqBool("on")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if qbt.IsGID(gid) {
			return nil, web.Errorf(409, "Torrents can’t use the VPN.")
		}
		if on && !a.Vpn.Enabled() {
			return nil, web.Errorf(409, "Turn on the VPN in Settings first.")
		}
		st, err := a.RPC.TellStatus(ctx, gid, []string{"status"})
		if err != nil {
			return nil, err
		}
		if s := st["status"]; s == "complete" || s == "removed" || s == "error" {
			return nil, web.Errorf(409, "This download has stopped. Add it again to change how it connects.")
		}
		proxy := ""
		if on {
			proxy = a.Vpn.ProxyURL()
		}
		if _, err := a.RPC.ChangeOption(ctx, gid, map[string]any{"all-proxy": proxy}); err != nil {
			return nil, err
		}
		a.Vpn.SetRouted(gid, on)
		a.Poller.Poke()
		how := "connects directly"
		if on {
			how = "uses the VPN"
		}
		a.Event("info", gid+" now "+how, map[string]any{"gid": gid})
		return ok(map[string]any{"vpn": on}), nil
	})
	r.POST("/api/after-all", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		action := b.StrOr("action", "")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if err := a.AfterAll.Set(action); err != nil {
			return nil, web.Errorf(400, "%s", err.Error())
		}
		a.Poller.Poke()
		return ok(a.AfterAll.Status()), nil
	})

	// ---- rules
	r.GET("/api/rules", func(ctx context.Context, req *web.Request) (any, error) {
		rl := a.Cfg.Rules()
		if rl == nil {
			rl = []any{}
		}
		return map[string]any{
			"enabled": a.Rules.Enabled(), "speed_source": a.Rules.SpeedSource(nil),
			"speed_sources": rules.SpeedSources, "rules": rl, "actions": rules.Actions,
			"triggers": a.Rules.TriggerLog(100), "state": a.Rules.PublicState(),
		}, nil
	})
	r.POST("/api/rules", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		list := b.OptDictList("rules")
		enabled := b.OptBool("enabled")
		source := b.OptStr("speed_source")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if enabled != nil {
			a.Cfg.Update(func(data, _ map[string]any) { data["rules_enabled"] = *enabled })
		}
		if source != nil {
			choice := strings.ToLower(strings.TrimSpace(*source))
			valid := false
			for _, s := range rules.SpeedSources {
				valid = valid || s == choice
			}
			if !valid {
				return nil, web.Errorf(400, "speed_source must be one of: %s", strings.Join(rules.SpeedSources, ", "))
			}
			a.Cfg.Update(func(data, user map[string]any) {
				data["rules_speed_source"] = choice
				user["rules_speed_source"] = choice
			})
		}
		if list != nil {
			var problems []string
			names := map[string]bool{}
			for _, rule := range list {
				label := "?"
				if v, has := rule["name"]; has {
					label = pyx.Str(v)
				}
				for _, p := range rules.Validate(rule) {
					problems = append(problems, label+": "+p)
				}
				name := ""
				if v, has := rule["name"]; has {
					name = pyx.Str(v)
				}
				if names[name] {
					problems = append(problems, "duplicate rule name "+pyRepr(name))
				}
				names[name] = true
			}
			if len(problems) > 0 {
				return nil, web.Errorf(400, "%s", strings.Join(problems, "; "))
			}
			anyList := make([]any, len(list))
			for i, rule := range list {
				anyList[i] = rule
			}
			a.Cfg.SetRules(anyList)
		}
		if err := a.Cfg.Save(); err != nil {
			return nil, err
		}
		a.Event("info", "Rules updated", nil)
		rl := a.Cfg.Rules()
		if rl == nil {
			rl = []any{}
		}
		return ok(map[string]any{"enabled": a.Rules.Enabled(), "speed_source": a.Rules.SpeedSource(nil), "rules": rl}), nil
	})
	r.POST("/api/rules/{name}/toggle", func(ctx context.Context, req *web.Request) (any, error) {
		name := req.Params["name"]
		b := web.ParseOptionalBody(req)
		enabled := b.OptBool("enabled")
		if err := b.Err(); err != nil {
			return nil, err
		}
		rl := a.Cfg.Rules()
		for _, item := range rl {
			rule, isMap := item.(map[string]any)
			if !isMap || rule["name"] != name {
				continue
			}
			if enabled == nil {
				cur, has := rule["enabled"]
				rule["enabled"] = has && !pyx.Truthy(cur)
			} else {
				rule["enabled"] = *enabled
			}
			a.Cfg.SetRules(rl)
			if err := a.Cfg.Save(); err != nil {
				return nil, err
			}
			word := "disabled"
			if rule["enabled"] == true {
				word = "enabled"
			}
			a.Event("info", "Rule "+name+" "+word, nil)
			return ok(map[string]any{"rule": rule}), nil
		}
		return nil, web.Errorf(404, "no rule named %s", pyRepr(name))
	})

	// ---- history
	r.GET("/api/history", func(ctx context.Context, req *web.Request) (any, error) {
		q := web.ParseQuery(req)
		limit := q.Int("limit", 200)
		status := q.OptStr("status")
		if err := q.Err(); err != nil {
			return nil, err
		}
		st := ""
		if status != nil {
			st = *status
		}
		entries := a.History.List(int(limit), st)
		if entries == nil {
			entries = []map[string]any{}
		}
		return map[string]any{"summary": a.History.Summary(), "entries": entries}, nil
	})
	r.GET("/api/history/{key:path}", func(ctx context.Context, req *web.Request) (any, error) {
		entry := a.History.Detail(req.Params["key"])
		if entry == nil {
			return nil, web.Errorf(404, "no such history entry")
		}
		return entry, nil
	})
	r.POST("/api/history/fetch", a.historyFetch)
	r.POST("/api/history/readd", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		key := b.Str("key")
		if err := b.Err(); err != nil {
			return nil, err
		}
		entry := a.History.Get(key)
		if entry == nil {
			return nil, web.Errorf(404, "no such history entry")
		}
		u := pyx.StrOr(entry["url"], "")
		if u == "" {
			return nil, web.Errorf(409, "no URL was recorded for this entry (torrent or metadata download)")
		}
		options := map[string]any{}
		if pyx.Truthy(entry["dir"]) {
			options["dir"] = entry["dir"]
		}
		shown := pyx.StrOr(entry["name"], "")
		if shown == "" {
			shown = u
		}
		if qbt.IsMagnet(u) && a.QB.Ready() {
			gid, err := a.QB.AddMagnet(ctx, u, CleanOptions(options), false, nil)
			if err != nil {
				return nil, err
			}
			a.Poller.Poke()
			a.Event("info", "Re-added from history: "+shown, nil)
			return ok(map[string]any{"gid": gid}), nil
		}
		if pyx.Truthy(entry["name"]) {
			options["out"] = pyBasename(pyx.Str(entry["name"]))
		}
		gid, err := a.RPC.AddURI(ctx, []string{u}, a.Vpn.Route([]string{u}, CleanOptions(options)), -1)
		if err != nil {
			return nil, err
		}
		a.Poller.Poke()
		a.Event("info", "Re-added from history: "+shown, nil)
		return ok(map[string]any{"gid": gid}), nil
	})
	r.POST("/api/history/remove", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		key := b.Str("key")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if !a.History.Remove(key) {
			return nil, web.Errorf(404, "no such history entry")
		}
		return ok(nil), nil
	})
	r.POST("/api/history-clear", func(ctx context.Context, req *web.Request) (any, error) {
		q := web.ParseQuery(req)
		purge := q.Bool("purge_aria2", true)
		if err := q.Err(); err != nil {
			return nil, err
		}
		removed := a.History.Clear()
		purged := false
		if purge {
			if _, err := a.RPC.PurgeResults(ctx); err == nil {
				purged = true
			} else if !isAria2(err) && !isTransport(err) {
				return nil, err
			}
		}
		a.Poller.Poke()
		msg := fmt.Sprintf("History cleared (%d record(s))", removed)
		if purged {
			msg += " and aria2's finished results purged"
		}
		a.Event("info", msg, nil)
		return ok(map[string]any{"removed": int64(removed), "purgedAria2Results": purged}), nil
	})

	// ---- browser intake, folders, windows
	r.GET("/api/intake/ping", func(ctx context.Context, req *web.Request) (any, error) {
		engine := "aria2"
		if a.QB.Ready() {
			engine = qbt.EngineName
		}
		running, has := a.Supervisor.Status()["running"]
		if !has {
			running = false
		}
		return map[string]any{"ok": true, "name": "Aria Download Manager", "version": Version,
			"aria2": running, "torrentEngine": engine, "defaultDir": a.Cfg.View().Aria2.Options["dir"],
			"socket": a.IPC.Path}, nil
	})
	r.POST("/api/intake/probe", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		u := b.Str("url")
		referer, cookie, ua := b.OptStr("referer"), b.OptStr("cookie"), b.OptStr("userAgent")
		choice := b.StrOr("vpn", "auto")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if qbt.IsMagnet(u) {
			return map[string]any{"ok": true, "kind": "torrent", "magnet": true, "name": MagnetName(u)}, nil
		}
		headers := map[string]string{}
		if deref(cookie) != "" {
			headers["Cookie"] = *cookie
		}
		if deref(referer) != "" {
			headers["Referer"] = *referer
		}
		if deref(ua) != "" {
			headers["User-Agent"] = *ua
		}
		through := a.Vpn.Wants(u, choice)
		proxy := ""
		if through {
			proxy = a.Vpn.ProxyURL()
		}
		info := a.probeLink(ctx, u, headers, 15, proxy)
		info["vpn"] = through
		info["vpnEnabled"] = a.Vpn.Enabled()
		if !pyx.Truthy(info["name"]) {
			info["name"] = pyBasename(strings.TrimRight(strings.SplitN(pyx.Str(info["finalUrl"]), "?", 2)[0], "/"))
		}
		asked := unquote(pyBasename(strings.TrimRight(strings.SplitN(u, "?", 2)[0], "/")))
		ct := strings.ToLower(pyx.StrOr(info["contentType"], ""))
		probe := asked
		if probe == "" {
			probe = pyx.Str(info["name"])
		}
		page := strings.Contains(ct, "html") && files.ExpectsBinary(probe)
		info["page"] = page
		if page && asked != "" {
			info["name"] = asked
		}
		if strings.Contains(ct, "bittorrent") || strings.HasSuffix(strings.ToLower(pyx.Str(info["name"])), ".torrent") {
			info["kind"] = "torrent"
		}
		return info, nil
	})
	r.GET("/api/folders", func(ctx context.Context, req *web.Request) (any, error) {
		q := web.ParseQuery(req)
		name := q.Str("name", "")
		if err := q.Err(); err != nil {
			return nil, err
		}
		base := a.Sorting.BaseDir()
		presets := []any{map[string]any{"label": "Downloads", "path": base, "category": ""}}
		seen := map[string]bool{base: true}
		for _, category := range routing.Categories {
			p := a.Sorting.FolderFor(category, "")
			if seen[p] {
				continue
			}
			seen[p] = true
			label := pyBasename(strings.TrimRight(p, "/"))
			if label == "" {
				label = strings.ToUpper(category[:1]) + category[1:]
			}
			presets = append(presets, map[string]any{"label": label, "path": p, "category": category})
		}
		suggested := ""
		if name != "" {
			suggested = a.Sorting.FolderFor(a.Sorting.CategoryOf(name), "")
		}
		return map[string]any{"base": base, "sorting": a.Sorting.Enabled(), "presets": presets,
			"suggested": suggested, "picker": compositor.PickerAvailable(), "extensions": a.Sorting.Extensions()}, nil
	})
	r.POST("/api/pick-folder", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		start := b.StrOr("start", "")
		title := b.StrOr("title", "Save downloads to")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if start == "" {
			start = a.Sorting.BaseDir()
		}
		chosen, picked := compositor.PickFolder(start, title)
		if !picked {
			return nil, web.Errorf(501, "no folder picker installed (zenity, kdialog or yad)")
		}
		return ok(map[string]any{"path": chosen}), nil
	})
	r.POST("/api/download/{gid}/open", func(ctx context.Context, req *web.Request) (any, error) {
		gid := req.Params["gid"]
		b := web.ParseBody(req)
		wantFolder := b.Bool("folder", false)
		file := b.OptStr("file")
		b.OptStr("key")
		if err := b.Err(); err != nil {
			return nil, err
		}
		var row *state.Row
		for _, d := range a.Store.Snapshot().Downloads {
			if d.GID == gid {
				row = d
				break
			}
		}
		if row == nil {
			return nil, web.Errorf(404, "no such download")
		}
		dir := row.Dir
		if deref(file) != "" {
			var list []any
			if qbt.IsGID(gid) {
				d, err := a.QB.Detail(ctx, gid)
				if err != nil {
					return nil, err
				}
				list = pyx.L(d["files"])
			} else {
				var err error
				if list, err = a.RPC.GetFiles(ctx, gid); err != nil {
					return nil, err
				}
			}
			target, err := reportedTarget(*file, filePaths(list), dir)
			if err != nil {
				return nil, err
			}
			return openReported(target, filepath.Dir(target), wantFolder)
		}
		return openReported(row.Path, dir, wantFolder)
	})
	r.POST("/api/history/open", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		wantFolder := b.Bool("folder", false)
		key := b.OptStr("key")
		file := b.OptStr("file")
		if err := b.Err(); err != nil {
			return nil, err
		}
		entry := a.History.Get(deref(key))
		if entry == nil {
			return nil, web.Errorf(404, "no such history entry")
		}
		dir := pyx.StrOr(entry["dir"], "")
		if deref(file) != "" {
			target, err := reportedTarget(*file, filePaths(pyx.L(entry["files"])), dir)
			if err != nil {
				return nil, err
			}
			return openReported(target, filepath.Dir(target), wantFolder)
		}
		return openReported(pyx.StrOr(entry["path"], ""), dir, wantFolder)
	})

	type floatReq struct {
		title         string
		width, height int64
		exact         bool
	}
	parseFloat := func(req *web.Request) (floatReq, error) {
		b := web.ParseBody(req)
		f := floatReq{title: b.Str("title"), width: b.Int("width", 0), height: b.Int("height", 0), exact: b.Bool("exact", false)}
		f.width = max(0, min(f.width, 4000))
		f.height = max(0, min(f.height, 4000))
		return f, b.Err()
	}
	r.POST("/api/window/float", func(ctx context.Context, req *web.Request) (any, error) {
		f, err := parseFloat(req)
		if err != nil {
			return nil, err
		}
		if !a.Cfg.View().FloatWindows {
			return ok(map[string]any{"floated": ""}), nil
		}
		return ok(map[string]any{"floated": compositor.FloatWindow(f.title, f.width, f.height, f.exact)}), nil
	})
	r.POST("/api/window/resize", func(ctx context.Context, req *web.Request) (any, error) {
		f, err := parseFloat(req)
		if err != nil {
			return nil, err
		}
		return ok(map[string]any{"by": compositor.ResizeWindow(f.title, f.width, f.height, f.exact)}), nil
	})
	r.POST("/api/window/column", func(ctx context.Context, req *web.Request) (any, error) {
		b := web.ParseBody(req)
		title := b.Str("title")
		exact := b.Bool("exact", true)
		width := b.Str("width")
		if err := b.Err(); err != nil {
			return nil, err
		}
		if _, known := compositor.ColumnWidths[width]; !known {
			return nil, web.Errorf(400, "width must be one of: half, two-thirds, full")
		}
		return ok(compositor.SizeColumn(title, width, exact)), nil
	})
	r.POST("/api/window/focus", func(ctx context.Context, req *web.Request) (any, error) {
		f, err := parseFloat(req)
		if err != nil {
			return nil, err
		}
		return ok(compositor.FocusWindow(f.title, f.exact)), nil
	})
	r.POST("/api/window/maximize", func(ctx context.Context, req *web.Request) (any, error) {
		f, err := parseFloat(req)
		if err != nil {
			return nil, err
		}
		return ok(compositor.ToggleMaximize(f.title, f.exact)), nil
	})

	r.POST("/api/intake/add", a.intakeAdd)
}

func filePaths(list []any) []string {
	out := make([]string, 0, len(list))
	for _, f := range list {
		out = append(out, pyx.StrOr(pyx.M(f)["path"], ""))
	}
	return out
}

func openReported(path, folder string, wantFolder bool) (any, error) {
	target := path
	if wantFolder {
		target = folder
		if target == "" {
			target = filepath.Dir(path)
			if path == "" {
				target = ""
			}
		}
	}
	if _, err := os.Stat(target); target == "" || err != nil {
		if wantFolder {
			return nil, web.Errorf(410, "the folder is no longer there")
		}
		return nil, web.Errorf(410, "the file is no longer there")
	}
	if !compositor.OpenPath(target) {
		return nil, web.Errorf(501, "nothing to open it with (xdg-open is not installed)")
	}
	return ok(map[string]any{"opened": target}), nil
}

func (a *App) setGlobalOptions(ctx context.Context, req *web.Request) (any, error) {
	b := web.ParseBody(req)
	raw := b.Dict("options", true)
	if err := b.Err(); err != nil {
		return nil, err
	}
	options := CleanOptions(raw)
	if len(options) == 0 {
		return nil, web.Errorf(400, "no options given")
	}
	pop := func(k string) any {
		v, has := options[k]
		if !has {
			return nil
		}
		delete(options, k)
		return v
	}
	wanted := pop(modes.DownloadOnlyKey)
	slowWanted := pop(limits.SlowKey)
	slowLimitRaw := pop(limits.SlowLimitKey)
	autostart := pop(appstart.Key)
	torrentApplied, err := a.setTorrentSettings(map[string]any{
		config.PieceOrderKey: pop(config.PieceOrderKey), config.StalledKey: pop(config.StalledKey),
		config.StalledBelowKey: pop(config.StalledBelowKey)})
	if err != nil {
		return nil, err
	}
	var slowLimit *string
	if slowLimitRaw != nil {
		l, err := limits.ValidSlowLimit(slowLimitRaw)
		if err != nil {
			return nil, web.Errorf(400, "%s", err.Error())
		}
		slowLimit = &l
	}
	queue := map[string]any{}
	for _, q := range qbt.QueueOptions {
		if v, has := options[q.Key]; has {
			queue[q.Key] = v
			delete(options, q.Key)
		}
	}
	queueApplied := map[string]any{}
	if len(queue) > 0 {
		applied, err := a.QB.SetQueueLimits(ctx, queue)
		var ve *qbt.ValueError
		var qe *qbt.Error
		switch {
		case errors.As(err, &ve):
			return nil, web.Errorf(400, "%s", err.Error())
		case errors.As(err, &qe):
			a.Event("warn", "qBittorrent did not take the new queue limits: "+err.Error(), nil)
			for k, v := range queue {
				queueApplied[k] = pyx.Str(v)
			}
		case err != nil:
			return nil, err
		default:
			queueApplied = applied
		}
	}
	if wanted != nil && limits.Truthy(wanted) != a.DownloadOnly.Enabled() {
		if err := a.DownloadOnly.Set(ctx, limits.Truthy(wanted)); err != nil {
			return nil, err
		}
		if err := a.QB.SetDownloadOnly(ctx); err != nil {
			return nil, err
		}
	}
	if slowWanted != nil || slowLimit != nil {
		var on *bool
		if slowWanted != nil {
			v := limits.Truthy(slowWanted)
			on = &v
		}
		if err := a.Slow.Set(ctx, on, slowLimit); err != nil {
			return nil, err
		}
	}
	slowApplied := map[string]any{}
	if slowWanted != nil {
		slowApplied[limits.SlowKey] = slowWanted
	}
	if slowLimit != nil {
		slowApplied[limits.SlowLimitKey] = *slowLimit
	}
	if autostart != nil {
		on := limits.Truthy(autostart)
		if on != appstart.Enabled() {
			if err := appstart.SetEnabled(on); err != nil {
				return nil, web.Errorf(500, "Could not change the login entry: %s", err.Error())
			}
			if on {
				a.Event("info", "The manager window opens at login", nil)
			} else {
				a.Event("info", "The manager window no longer opens at login", nil)
			}
		}
		slowApplied[appstart.Key] = boolStr(on)
	}
	if len(options) == 0 {
		applied := map[string]any{}
		for k, v := range torrentApplied {
			applied[k] = v
		}
		for k, v := range queueApplied {
			applied[k] = v
		}
		for k, v := range slowApplied {
			applied[k] = v
		}
		if wanted != nil {
			applied[modes.DownloadOnlyKey] = wanted
		}
		a.Event("info", "Global options updated: "+strings.Join(sortedKeys(applied), ", "), nil)
		a.Poller.Poke()
		return ok(map[string]any{"applied": applied, "pending": map[string]any{}}), nil
	}
	held := a.DownloadOnly.Enabled()
	if _, has := options["max-overall-upload-limit"]; !has {
		held = false
	}
	slowHeld := a.Slow.Enabled()
	if _, has := options["max-overall-download-limit"]; !has {
		slowHeld = false
	}
	live := pyx.CopyShallow(options)
	if held {
		delete(live, "max-overall-upload-limit")
	}
	if slowHeld {
		delete(live, "max-overall-download-limit")
	}
	if len(live) > 0 {
		if _, err := a.RPC.ChangeGlobalOption(ctx, live); err != nil {
			return nil, err
		}
	}
	if err := a.QB.SetGlobalLimits(ctx, options); err != nil {
		var qe *qbt.Error
		if !errors.As(err, &qe) {
			return nil, err
		}
		a.Event("warn", "qBittorrent did not take the new limits: "+err.Error(), nil)
	}
	persist := map[string]any{}
	for k, v := range options {
		if _, isList := v.([]any); !isList {
			persist[k] = v
		}
	}
	a.Cfg.Update(func(data, user map[string]any) {
		for _, holder := range []map[string]any{data, user} {
			opts := config_section(config_section(holder, "aria2"), "options")
			for k, v := range persist {
				opts[k] = v
			}
		}
	})
	if err := a.Cfg.Save(); err != nil {
		return nil, err
	}
	now, err := a.RPC.GetGlobalOption(ctx)
	if err != nil {
		now = map[string]any{}
	}
	applied, pending := map[string]any{}, map[string]any{}
	for k, v := range options {
		_, isList := v.([]any)
		cur, has := now[k]
		switch {
		case isList || len(now) == 0 || (held && k == "max-overall-upload-limit") || (slowHeld && k == "max-overall-download-limit"):
			applied[k] = v
		case has && pyx.Str(cur) == pyx.Str(v):
			applied[k] = v
		default:
			pending[k] = v
		}
	}
	if wanted != nil {
		applied[modes.DownloadOnlyKey] = wanted
	}
	for k, v := range queueApplied {
		applied[k] = v
	}
	for k, v := range slowApplied {
		applied[k] = v
	}
	for k, v := range torrentApplied {
		applied[k] = v
	}
	note := ""
	if len(applied) > 0 {
		note = "Global options updated: " + strings.Join(sortedKeys(applied), ", ")
	}
	if len(pending) > 0 {
		if note != "" {
			note += "; "
		}
		note += "saved for next aria2c start (not changeable while running): " + strings.Join(sortedKeys(pending), ", ")
	}
	a.Event("info", note, nil)
	a.Poller.Poke()
	return ok(map[string]any{"applied": applied, "pending": pending}), nil
}

func config_section(holder map[string]any, name string) map[string]any {
	m, isMap := holder[name].(map[string]any)
	if !isMap {
		m = map[string]any{}
		holder[name] = m
	}
	return m
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (a *App) historyFetch(ctx context.Context, req *web.Request) (any, error) {
	b := web.ParseBody(req)
	key := b.Str("key")
	indices := b.IntList("indices", false)
	var levels map[string]int64
	if b.Any("levels") != nil {
		levels = b.IntDict("levels", false)
	}
	if err := b.Err(); err != nil {
		return nil, err
	}
	entry := a.History.Detail(key)
	if entry == nil {
		return nil, web.Errorf(404, "no such history entry")
	}
	magnet := pyx.StrOr(entry["magnet"], "")
	if magnet == "" {
		if u := pyx.StrOr(entry["url"], ""); strings.HasPrefix(u, "magnet:") {
			magnet = u
		}
	}
	if magnet == "" {
		return nil, web.Errorf(409, "this entry has no magnet link or info hash to add it again by")
	}
	have := map[int64]bool{}
	for _, f := range pyx.L(entry["files"]) {
		fm := pyx.M(f)
		if pyx.Truthy(fm["selected"]) && pyx.Truthy(fm["exists"]) {
			if n, isInt := pyx.Int(fm["index"]); isInt {
				have[n] = true
			}
		}
	}
	set := map[int64]bool{}
	intLevels := map[int64]int64{}
	if levels != nil {
		for k, v := range levels {
			n, err := strconv.ParseInt(strings.TrimSpace(k), 10, 64)
			if err != nil {
				return nil, web.Errorf(400, "invalid literal for int() with base 10: %s", pyRepr(k))
			}
			intLevels[n] = v
			if v > 0 {
				set[n] = true
			}
		}
	} else {
		for _, n := range indices {
			set[n] = true
		}
		for n := range have {
			set[n] = true
		}
	}
	chosen := make([]int64, 0, len(set))
	for n := range set {
		chosen = append(chosen, n)
	}
	sort.Slice(chosen, func(i, j int) bool { return chosen[i] < chosen[j] })
	if len(chosen) == 0 {
		return nil, web.Errorf(400, "pick at least one file")
	}
	directory := pyx.StrOr(entry["dir"], "")
	if directory == "" {
		directory = a.Sorting.BaseDir()
	}
	parts := make([]string, len(chosen))
	chosenAny := make([]any, len(chosen))
	for i, n := range chosen {
		parts[i] = strconv.FormatInt(n, 10)
		chosenAny[i] = n
	}
	var gid string
	var err error
	if qbt.IsGID(pyx.StrOr(entry["gid"], "")) && a.QB.Ready() {
		gid, err = a.QB.AddMagnet(ctx, magnet, map[string]any{"dir": directory, "pause-metadata": "true"}, false, nil)
		if err != nil {
			return nil, err
		}
		go a.qbSelectWhenReady(gid, chosen, levels)
	} else {
		gid, err = a.RPC.AddURI(ctx, []string{magnet}, map[string]any{
			"dir": directory, "select-file": strings.Join(parts, ","), "check-integrity": "true"}, -1)
		if err != nil {
			return nil, err
		}
	}
	if len(intLevels) == 0 {
		for _, n := range chosen {
			intLevels[n] = 1
		}
	}
	a.History.SetLevels(key, intLevels)
	more := 0
	for _, n := range chosen {
		if !have[n] {
			more++
		}
	}
	a.Event("info", fmt.Sprintf("Fetching %d more file(s) of %s", more, pyx.StrOr(entry["name"], "")), map[string]any{"gid": gid})
	a.Poller.Poke()
	return ok(map[string]any{"gid": gid, "select-file": chosenAny}), nil
}

// qbSelectWhenReady: qBittorrent knows a magnet's files only once its metadata is in.
func (a *App) qbSelectWhenReady(gid string, chosen []int64, levels map[string]int64) {
	ctx := context.Background()
	for i := 0; i < 240; i++ {
		if d, err := a.QB.Detail(ctx, gid); err == nil && len(pyx.L(d["files"])) > 0 {
			if len(levels) > 0 {
				err = func() error { _, e := a.QB.SetLevels(ctx, gid, levels); return e }()
			} else {
				err = a.QB.Select(ctx, gid, chosen)
			}
			if err == nil {
				err = a.QB.Client.Simple(ctx, "recheck", []string{qbt.HashOf(gid)})
			}
			if err == nil {
				err = a.QB.Resume(ctx, gid)
			}
			if err == nil {
				return
			}
		}
		time.Sleep(time.Second)
	}
}

func (a *App) intakeAdd(ctx context.Context, req *web.Request) (any, error) {
	b := web.ParseBody(req)
	target := b.OptStr("target")
	remoteFolder := b.OptStr("remoteFolder")
	torrentFiles := b.OptStrList("torrentFiles")
	u := b.OptStr("url")
	urls := b.StrList("urls", false)
	filename := b.OptStr("filename")
	dir := b.OptStr("dir")
	referer, cookie, ua := b.OptStr("referer"), b.OptStr("cookie"), b.OptStr("userAgent")
	rawHeaders := b.Any("headers")
	opts := b.Dict("options", false)
	paused := b.Bool("paused", false)
	source := b.OptStr("source")
	if err := b.Err(); err != nil {
		return nil, err
	}
	var headerMap map[string]any
	var headerList []string
	switch h := rawHeaders.(type) {
	case nil:
		headerMap = map[string]any{}
	case map[string]any:
		headerMap = h
	case []any:
		for _, item := range h {
			headerList = append(headerList, pyx.Str(item))
		}
	default:
		return nil, &web.HTTPError{Status: 422, Detail: []any{map[string]any{"type": "dict_type",
			"loc": []any{"body", "headers"}, "msg": "Input should be a valid dictionary", "input": h}}}
	}
	uris := SplitURIs(urls, strPtrVal(u))
	if len(uris) == 0 {
		return nil, web.Errorf(400, "no url given")
	}
	if err := RefuseUnfetchable(uris); err != nil {
		return nil, err
	}
	trimmedName := strings.TrimSpace(deref(filename))
	if t := a.routeTarget(target); t != "" {
		extra := headerMap
		if headerMap == nil {
			extra = map[string]any{}
			for k, v := range headerDict(toAnyList(headerList)) {
				extra[k] = v
			}
		}
		headers := remoteHeaders(extra, cookie, referer, ua)
		if own := a.agentFor(ctx, uris, strMap(headers), ua, "auto"); own != ua {
			headers["User-Agent"] = *own
		}
		src := deref(source)
		if src == "" {
			src = "browser"
		}
		res, err := a.toPhone(t, uris, headers, phoneAdd{page: deref(referer), name: pyBasename(trimmedName),
			folder: deref(remoteFolder), paused: paused, source: src, torrentFiles: torrentFiles})
		if err != nil {
			return nil, err
		}
		a.Store.SetCapturedAt(nowF())
		return res, nil
	}
	options := CleanOptions(opts)
	netChoice, has := options[vpn.ChoiceKey]
	if !has {
		netChoice = "auto"
	}
	delete(options, vpn.ChoiceKey)
	var headers []string
	if l, isList := options["header"].([]any); isList {
		for _, h := range l {
			headers = append(headers, pyx.Str(h))
		}
		delete(options, "header")
	} else if pyx.Truthy(options["header"]) {
		headers = append(headers, pyx.Str(options["header"]))
		delete(options, "header")
	}
	if headerMap != nil {
		for _, k := range sortedKeys(headerMap) {
			if v := pyx.Str(headerMap[k]); k != "" && pyx.Truthy(headerMap[k]) {
				headers = append(headers, k+": "+v)
			}
		}
	} else {
		for _, h := range headerList {
			if strings.TrimSpace(h) != "" {
				headers = append(headers, h)
			}
		}
	}
	if deref(cookie) != "" {
		headers = append(headers, "Cookie: "+*cookie)
	}
	if len(headers) > 0 {
		options["header"] = toAnyList(headers)
	}
	if deref(referer) != "" {
		options["referer"] = *referer
	}
	if deref(dir) != "" {
		options["dir"] = *dir
	}
	if deref(filename) != "" {
		out := pyBasename(trimmedName)
		if out == "" {
			out = trimmedName
		}
		options["out"] = out
	}
	if paused {
		options["pause"] = "true"
	}
	fetch := map[string]string{}
	for _, line := range headers {
		name, value, _ := strings.Cut(line, ":")
		if strings.TrimSpace(name) != "" && strings.TrimSpace(value) != "" {
			fetch[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
	}
	if deref(referer) != "" {
		fetch["Referer"] = *referer
	}
	ua = a.agentFor(ctx, uris, fetch, ua, pyx.Str(netChoice))
	if deref(ua) != "" {
		options["user-agent"] = *ua
		fetch["User-Agent"] = *ua
	}
	torrentOptions := map[string]any{}
	for _, k := range []string{"dir", "pause", "download-only", "pause-metadata", "max-download-limit", "max-upload-limit"} {
		if v, has := options[k]; has {
			torrentOptions[k] = v
		}
	}
	namedTorrent := strings.HasSuffix(strings.ToLower(trimmedName), ".torrent")
	existing := []string{}
	qbGIDs, rest, err := a.addToQB(ctx, uris, torrentOptions, paused, fetch, namedTorrent, &existing)
	if err != nil {
		return nil, err
	}
	gids := append([]string{}, qbGIDs...)
	for _, uri := range rest {
		o := pyx.CopyShallow(options)
		o[vpn.ChoiceKey] = netChoice
		g, err := a.RPC.AddURI(ctx, []string{uri}, a.Vpn.Route([]string{uri}, o), -1)
		if err != nil {
			return nil, err
		}
		gids = append(gids, g)
	}
	a.Store.SetCapturedAt(nowF())
	a.Poller.Poke()
	origin := deref(source)
	if origin == "" {
		origin = "browser"
	}
	first := pyBasename(strings.SplitN(uris[0], "?", 2)[0])
	if first == "" {
		first = uris[0]
	}
	msg := "Browser queued " + first
	if len(uris) > 1 {
		msg += fmt.Sprintf(" (+%d more)", len(uris)-1)
	}
	a.Event("info", msg, map[string]any{"gids": gidsAny(gids), "source": origin})
	return map[string]any{"ok": true, "gids": gidsAny(gids), "count": int64(len(gids)), "existing": gidsAny(existing)}, nil
}

func toAnyList(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}
