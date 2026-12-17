// Package app wires the manager together and holds every API route (the Go
// counterpart of api.py's create_app).
package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/afterall"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/files"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/finishing"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/history"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/media"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/modes"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/priorities"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/qbt"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/remote"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/routing"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/rules"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/session"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/timeline"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/vpn"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/ipc"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/web"
)

// Version of the manager.
const Version = "1.1.1"

// App is the running manager.
type App struct {
	Cfg          *config.Config
	RPC          *aria2.Client
	Store        *state.Store
	Supervisor   *aria2.Supervisor
	Rules        *rules.Engine
	Poller       *state.Poller
	IPC          *ipc.Server
	Router       *web.Router
	DownloadOnly *modes.DownloadOnly
	Sorting      *routing.Router
	Finisher     *finishing.Finisher
	AfterAll     *afterall.AfterAll
	QB           *qbt.Engine
	Vpn          *vpn.Vpn
	Slow         *modes.SlowMode
	Remote       *remote.Engine
	Session      *session.Session
	History      *history.History
	Priorities   *priorities.FilePriorities
	Timeline     *timeline.Timeline
	Media        *media.Jobs

	mu              sync.Mutex
	clearedMetadata map[string]bool
	agents          agentBook
	sniffed         map[string]bool
	enrichScheduled bool

	startHooks []func(ctx context.Context)
	stopHooks  []func()
}

// Event logs to the store.
func (a *App) Event(level, msg string, extra map[string]any) { a.Store.AddEvent(level, msg, extra) }

func extra(fn func() map[string]any) func() (any, error) {
	return func() (any, error) { return fn(), nil }
}

// New builds the manager from its config.
func New(cfg *config.Config) *App {
	a := &App{Cfg: cfg, Store: state.NewStore(500), Router: &web.Router{},
		clearedMetadata: map[string]bool{}, sniffed: map[string]bool{}}
	view := cfg.View()
	a.RPC = aria2.New(view.Aria2.Host, int(view.Aria2.Port), view.Aria2.Secret, 30*time.Second)
	a.Supervisor = aria2.NewSupervisor(cfg, a.RPC, a.Event)
	a.Rules = rules.New(cfg, a.RPC, a.Store)
	a.Poller = state.NewPoller(a.RPC, a.Store, a.Supervisor, a.Rules,
		cfg.View().PollInterval, cfg.View().PollIntervalIdle)
	a.DownloadOnly = modes.NewDownloadOnly(cfg, a.RPC, a.Event)
	a.Sorting = routing.New(cfg, a.RPC, a.Event)
	a.Finisher = finishing.New(a.Event)
	a.Rules.Finisher = a.Finisher
	a.Rules.CategoryOf = a.Sorting.CategoryOf
	a.Rules.QBMove = func(ctx context.Context, gid string) error {
		_, err := a.QB.Move(ctx, gid, 0, "POS_END")
		return err
	}
	a.AfterAll = afterall.New(cfg, a.Store, a.Finisher, a.Event)
	a.RPC.SetPrepareAdd(func(options map[string]any, uris []string, torrent string) map[string]any {
		for _, k := range qbt.QBOnlyOptions {
			delete(options, k)
		}
		prepared := a.Sorting.Apply(a.DownloadOnly.Prepare(options), uris, torrent)
		if torrent != "" {
			return prepared
		}
		return a.keepExisting(prepared)
	})
	a.QB = qbt.NewEngine(cfg, a.Event)
	a.Vpn = vpn.New(cfg, config.StateDir(), a.Event)
	a.QB.PrepareTorrent = func(options map[string]any, data []byte) map[string]any {
		return a.Sorting.Apply(options, nil, base64.StdEncoding.EncodeToString(data))
	}
	a.Slow = modes.NewSlowMode(cfg, a.RPC, a.QB, a.Event)
	a.Poller.AddSource(a.QB.Poll)
	remote.AppVersion = Version
	a.Remote = remote.NewEngine(cfg, config.StateDir(), a.Event, a.Poller.Poke)
	a.Remote.FolderFor = func(name string) string {
		if !a.Sorting.Enabled() {
			return a.Sorting.BaseDir()
		}
		return a.Sorting.FolderFor(a.Sorting.CategoryOf(name), "")
	}
	a.Rules.PhoneDelete = a.Remote.DeleteCopied
	a.Remote.OnCopied = func(dl *state.Row) {
		// Recorded now: deleted from the phone, the row is gone by the next poll.
		a.History.Observe(&state.Snapshot{Downloads: []*state.Row{dl}})
		a.Rules.Copied(context.Background(), dl)
	}
	a.Poller.AddRemoteSource(a.Remote.Rows)
	a.Poller.AddExtra("remote", extra(a.Remote.PublicState))
	a.Session = session.New(filepath.Join(config.StateDir(), "session.json"), a.Event)
	a.Session.Bind(a.RPC, a.QB)
	a.Poller.SetSession(a.Session)
	a.Poller.AddExtra("session", extra(a.Session.PublicState))
	a.Poller.AddExtra("capturedAt", func() (any, error) {
		if t := a.Store.CapturedAt(); t != 0 {
			return t, nil
		}
		return nil, nil
	})
	a.Poller.AddExtra("qbittorrent", extra(a.QB.PublicState))
	a.Poller.AddObserver(aria2View(a.Sorting.Observe))
	a.Poller.AddObserver(aria2View(a.DownloadOnly.Observe))
	a.Poller.AddExtra("torrent", extra(a.DownloadOnly.PublicState))
	a.Poller.AddExtra("slowMode", extra(a.Slow.PublicState))
	a.Poller.AddObserver(aria2View(a.forgetMetadata))
	a.Poller.AddObserver(aria2View(a.catchPages))
	a.History = history.New(cfg)
	a.Priorities = priorities.New(filepath.Join(filepath.Dir(a.History.Path()), "priorities.json"),
		a.RPC, cfg, a.DownloadOnly, a.Event)
	a.DownloadOnly.Exempt = a.Priorities.Holding
	a.Poller.AddObserver(aria2View(a.Priorities.Observe))
	a.Timeline = timeline.New(filepath.Join(filepath.Dir(a.History.Path()), "timeline.json"))
	a.Poller.AddObserver(a.Timeline.Observe)
	a.Poller.AddObserver(a.History.Observe)
	a.Poller.AddObserver(func(*state.Snapshot) { a.enrichHistorySoon() })
	a.Media = media.NewJobs(media.EventFunc(a.Event), cfg.View().MediaMaxParallel, 30)
	a.Poller.AddExtra("media", extra(a.Media.PublicState))
	a.Poller.AddExtra("vpn", extra(a.Vpn.Status))
	a.Poller.AddExtra("finishing", func() (any, error) { return a.Finisher.PublicState(), nil })
	a.Poller.AddExtra("afterAll", extra(a.AfterAll.Status))
	a.Poller.AddObserver(a.AfterAll.Observe)
	a.Poller.AddObserver(func(snap *state.Snapshot) { a.Vpn.Observe(snap, a.RPC) })

	a.IPC = ipc.New(a.Router, a.Store, ipc.SocketPathFor(cfg))
	a.Router.MapError = a.mapError
	a.routes()
	return a
}

// aria2View: an observer that acts through aria2's RPC sees aria2's rows only.
func aria2View(fn func(*state.Snapshot)) func(*state.Snapshot) {
	return func(snap *state.Snapshot) { fn(snap.Aria2Only()) }
}

// keepExisting: with continue on, a file already at the path that aria2 did
// not start (no .aria2 beside it) is kept; aria2 numbers the new one instead.
func (a *App) keepExisting(options map[string]any) map[string]any {
	resume, ok := options["continue"]
	if !ok {
		resume = a.Cfg.View().Aria2.Opt("continue", "false")
	}
	name := ""
	if pyx.Truthy(options["out"]) {
		name = strings.TrimSpace(pyx.Str(options["out"]))
	}
	if strings.ToLower(strings.TrimSpace(pyx.Str(resume))) != "true" || name == "" {
		return options
	}
	folder := ""
	if pyx.Truthy(options["dir"]) {
		folder = pyx.Str(options["dir"])
	} else {
		folder = a.Cfg.View().Aria2.Dir()
	}
	p := filepath.Join(expandUser(folder), name)
	if exists(p) && !exists(p+".aria2") {
		options = pyx.CopyShallow(options)
		options["continue"] = "false"
	}
	return options
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return config.Expand(p)
	}
	return p
}

// forgetMetadata drops a magnet's finished metadata husk once the real
// torrent exists.
func (a *App) forgetMetadata(snapshot *state.Snapshot) {
	live := map[string]bool{}
	for _, row := range snapshot.Downloads {
		gid := row.GID
		live[gid] = true
		if !(row.IsMetadata && row.Is(state.StatusComplete)) || len(row.FollowedBy) == 0 {
			continue
		}
		a.mu.Lock()
		done := a.clearedMetadata[gid]
		a.clearedMetadata[gid] = true
		a.mu.Unlock()
		if done {
			continue
		}
		go func(gid string) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := a.RPC.RemoveResult(ctx, gid); err != nil {
				a.mu.Lock()
				delete(a.clearedMetadata, gid)
				a.mu.Unlock()
			}
		}(gid)
	}
	a.mu.Lock()
	for g := range a.clearedMetadata {
		if !live[g] {
			delete(a.clearedMetadata, g)
		}
	}
	a.mu.Unlock()
}

// catchPages stops a download whose server sent a web page instead of the
// file, and deletes the page.
func (a *App) catchPages(snapshot *state.Snapshot) {
	live := map[string]bool{}
	for _, row := range snapshot.Downloads {
		gid := row.GID
		live[gid] = true
		a.mu.Lock()
		seen := a.sniffed[gid]
		a.mu.Unlock()
		if seen || row.IsTorrent || row.IsMetadata {
			continue
		}
		if (!row.Is(state.StatusActive) && !row.Is(state.StatusComplete)) || row.Completed == 0 {
			continue
		}
		path := row.Path
		if !files.ExpectsBinary(path) {
			a.mu.Lock()
			a.sniffed[gid] = true
			a.mu.Unlock()
			continue
		}
		verdict := files.StartsLikeHTML(path)
		if verdict < 0 {
			continue
		}
		a.mu.Lock()
		a.sniffed[gid] = true
		a.mu.Unlock()
		if verdict == 1 {
			go a.dropPage(row)
		}
	}
	a.mu.Lock()
	for g := range a.sniffed {
		if !live[g] {
			delete(a.sniffed, g)
		}
	}
	a.mu.Unlock()
}

func (a *App) dropPage(row *state.Row) {
	gid, path := row.GID, row.Path
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = a.removeFromAria2(ctx, gid, true, true)
	root := row.Dir
	if root == "" {
		root = filepath.Dir(path)
	}
	files.Delete([]string{path}, []string{root})
	a.Event("error", filepath.Base(path)+": the site sent a web page instead of the file "+
		"(usually a captcha, a login or a one-time link). Download it in the browser.",
		map[string]any{"gid": gid, "url": row.FirstURI})
}

// OnStart / OnStop add lifecycle steps (run in order; stops in reverse).
func (a *App) OnStart(f func(ctx context.Context)) { a.startHooks = append(a.startHooks, f) }
func (a *App) OnStop(f func())                     { a.stopHooks = append(a.stopHooks, f) }

// Start brings the manager up. The socket comes first and is fatal: a second
// manager must find out before it touches aria2c.
func (a *App) Start(ctx context.Context) error {
	if err := a.IPC.Start(); err != nil {
		return err
	}
	a.Event("info", "Aria Download Manager "+Version+" starting", nil)
	if err := a.Supervisor.Start(); err != nil {
		a.Supervisor.SetLastError(err.Error())
		a.Event("error", "aria2c unavailable: "+err.Error(), nil)
	}
	// Say whether aria2c came up now, not after the first poll.
	snap := a.Store.Snapshot().Copy()
	snap.TS = state.Now()
	snap.Aria2 = a.Supervisor.Status()
	a.Store.SetSnapshot(snap)
	// A managed aria2c got the caps on its command line; an adopted one is told.
	if a.DownloadOnly.Enabled() {
		if err := a.DownloadOnly.Apply(ctx); err != nil {
			a.Event("error", "Could not cap torrent uploads: "+err.Error(), nil)
		}
	}
	if a.Slow.Enabled() {
		if _, err := a.RPC.ChangeGlobalOption(ctx, map[string]any{"max-overall-download-limit": a.Slow.Limit()}); err != nil {
			a.Event("error", "Could not turn slow mode on: "+err.Error(), nil)
		}
	}
	a.QB.Start(ctx)
	a.Vpn.Start()
	if err := a.Remote.Start(); err != nil {
		a.Event("error", "Remote downloads unavailable: "+err.Error(), nil)
	}
	for _, f := range a.startHooks {
		f(ctx)
	}
	a.Poller.Start()
	a.Event("info", "IPC socket listening at "+a.IPC.Path, nil)
	return nil
}

// Stop shuts everything down.
func (a *App) Stop() {
	a.Store.Publish(state.Message{Type: "shutdown", Data: map[string]any{"ok": true}})
	a.IPC.Stop()
	a.Media.Shutdown()
	a.History.Save(true)
	a.Timeline.Save(true)
	a.Poller.Stop()
	for i := len(a.stopHooks) - 1; i >= 0; i-- {
		a.stopHooks[i]()
	}
	a.Remote.Stop()
	a.QB.Stop()
	a.Vpn.Stop()
	a.Supervisor.Stop()
	a.RPC.Close()
}

// mapError is the exception handlers: aria2 errors are 502, an unreachable
// aria2 is 503.
func (a *App) mapError(err error) (int, any, bool) {
	var qerr *qbt.Error
	if errors.As(err, &qerr) {
		code := 502
		switch qerr.Status {
		case 400, 404, 409, 415:
			code = qerr.Status
		}
		return code, map[string]any{"ok": false, "error": qerr.Message}, true
	}
	var rerr *remote.Error
	if errors.As(err, &rerr) {
		return rerr.Status, map[string]any{"ok": false, "error": rerr.Message}, true
	}
	var aerr *aria2.Error
	if errors.As(err, &aerr) {
		return 502, map[string]any{"ok": false, "error": aerr.Message, "code": aerr.Code, "method": aerr.Method}, true
	}
	var herr *aria2.HTTPStatusError
	if errors.As(err, &herr) {
		return 502, map[string]any{"ok": false, "error": fmt.Sprintf("aria2 replied HTTP %d: %s", herr.Status, herr.Message)}, true
	}
	if isTransport(err) {
		hint := "aria2c is not running."
		if !a.Supervisor.Managed() {
			hint = "No aria2c reachable at " + a.RPC.URL() + "."
		}
		detail := a.Supervisor.LastError()
		if detail == "" {
			detail = err.Error()
		}
		return 503, map[string]any{"ok": false, "error": strings.TrimSpace(hint + " " + detail)}, true
	}
	return 0, nil, false
}

func isTransport(err error) bool {
	var uerr *url.Error
	var nerr net.Error
	return errors.As(err, &uerr) || errors.As(err, &nerr) || errors.Is(err, syscall.ECONNREFUSED)
}

func (a *App) routesMeta(r *web.Router) {
	r.GET("/api/state", func(ctx context.Context, req *web.Request) (any, error) {
		return a.Store.Snapshot(), nil
	})
	r.GET("/api/config", func(ctx context.Context, req *web.Request) (any, error) {
		return a.Cfg.Public(), nil
	})
	r.POST("/api/restart", func(ctx context.Context, req *web.Request) (any, error) {
		// Exit so the service manager brings us back, rereading config.yaml.
		go func() {
			time.Sleep(200 * time.Millisecond)
			_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
		}()
		return map[string]any{"ok": true, "restarting": true}, nil
	})
	r.POST("/api/shutdown", func(ctx context.Context, req *web.Request) (any, error) {
		// The full shutdown (aria2c and every other child stopped). A systemd
		// service with Restart=always comes back: stop that through systemctl
		// (app/aria-download-manager-app --exit does).
		go func() {
			time.Sleep(200 * time.Millisecond)
			_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
		}()
		return map[string]any{"ok": true, "stopping": true}, nil
	})
	r.POST("/api/aria2/restart", func(ctx context.Context, req *web.Request) (any, error) {
		if err := a.Supervisor.Restart(); err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return map[string]any{"ok": true, "status": a.Supervisor.Status()}, nil
	})
	r.GET("/api/log", func(ctx context.Context, req *web.Request) (any, error) {
		q := web.ParseQuery(req)
		limit := q.Int("limit", 200)
		if err := q.Err(); err != nil {
			return nil, err
		}
		trig := a.Rules.TriggerLog(100)
		if len(trig) > 100 {
			trig = trig[:100]
		}
		return map[string]any{"events": a.Store.EventList(int(limit)), "triggers": trig}, nil
	})
}
