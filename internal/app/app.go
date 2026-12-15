// Package app wires the manager together and holds every API route (the Go
// counterpart of api.py's create_app).
package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"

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
	Cfg        *config.Config
	RPC        *aria2.Client
	Store      *state.Store
	Supervisor *aria2.Supervisor
	Poller     *state.Poller
	IPC        *ipc.Server
	Router     *web.Router

	// Shutdown asks main to exit (POST /api/restart).
	Shutdown func()

	startHooks []func(ctx context.Context)
	stopHooks  []func()
}

// Event logs to the store.
func (a *App) Event(level, msg string, extra map[string]any) { a.Store.AddEvent(level, msg, extra) }

// New builds the manager from its config.
func New(cfg *config.Config) *App {
	a := &App{Cfg: cfg, Store: state.NewStore(500), Router: &web.Router{}}
	rpcCfg := pyx.M(cfg.Get("aria2.rpc"))
	a.RPC = aria2.New(pyx.StrOr(rpcCfg["host"], "127.0.0.1"), int(pyx.IntOr(rpcCfg["port"], 6800)),
		pyx.StrOr(rpcCfg["secret"], ""), 30*time.Second)
	a.Supervisor = aria2.NewSupervisor(cfg, a.RPC, a.Event)
	a.Poller = state.NewPoller(a.RPC, a.Store, a.Supervisor, nil,
		cfg.Float("poll_interval", 1.0), cfg.Float("poll_interval_idle", 2.0))
	a.IPC = ipc.New(a.Router, a.Store, ipc.SocketPathFor(cfg))
	a.Router.MapError = a.mapError
	a.routesMeta()
	return a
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
		a.Event("error", "aria2c unavailable: "+err.Error(), nil)
	}
	// Say whether aria2c came up now, not after the first poll.
	snap := pyx.CopyShallow(a.Store.Snapshot())
	snap["ts"] = state.Now()
	snap["aria2"] = a.Supervisor.Status()
	a.Store.SetSnapshot(snap)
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
	a.Poller.Stop()
	for i := len(a.stopHooks) - 1; i >= 0; i-- {
		a.stopHooks[i]()
	}
	a.Supervisor.Stop()
	a.RPC.Close()
}

// mapError is the exception handlers: aria2 errors are 502, an unreachable
// aria2 is 503.
func (a *App) mapError(err error) (int, any, bool) {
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

func (a *App) routesMeta() {
	r := a.Router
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
	r.POST("/api/aria2/restart", func(ctx context.Context, req *web.Request) (any, error) {
		if err := a.Supervisor.Restart(); err != nil {
			return nil, err
		}
		a.Poller.Poke()
		return map[string]any{"ok": true, "status": a.Supervisor.Status()}, nil
	})
}
