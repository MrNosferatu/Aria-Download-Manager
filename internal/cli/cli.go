// Package cli is the manager's command line: serve, the install helpers,
// the native-messaging host and the open helper.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/app"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/ipc"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// Run the command line; the exit code.
func Run(argv []string) int { return run(argv) }

func run(argv []string) int {
	fs := flag.NewFlagSet("aria-download-manager", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: aria-download-manager [options]\n\n"+
			"Background aria2c server for the browser extension and the DankMaterialShell\n"+
			"widget, reachable only through its Unix socket.\n\noptions:")
		fs.PrintDefaults()
	}
	var configPath string
	fs.StringVar(&configPath, "c", "", "config file (default: ./config.yaml)")
	fs.StringVar(&configPath, "config", "", "config file (default: ./config.yaml)")
	noAria2 := fs.Bool("no-aria2", false, "do not spawn aria2c; attach to an already-running RPC instance")
	printConfig := fs.Bool("print-config", false, "print the effective config and exit")
	printArgv := fs.Bool("print-argv", false, "print the aria2c command line that would be used and exit")
	installNative := fs.Bool("install-native-host", false, "register the browser extension's native-messaging host (IPC bridge) and exit")
	installDesktop := fs.Bool("install-desktop-entry", false, "register the handler for .torrent files and magnet links, and exit")
	installApp := fs.Bool("install-app", false, "add the manager window to the app menu and open it at login, and exit")
	noAutostart := fs.Bool("no-autostart", false, "with --install-app: do not open the window at login (when not chosen yet)")
	uninstallApp := fs.Bool("uninstall-app", false, "remove the window's menu and login entries, and exit")
	var chromeIDs multi
	fs.Var(&chromeIDs, "chrome-extension-id", "with --install-native-host: allow this Chromium extension id (repeatable)")
	version := fs.Bool("version", false, "print the version and exit")
	fs.BoolVar(version, "V", false, "print the version and exit")
	if len(argv) > 0 && argv[0] == "native-host" {
		return nativeHost(argv[1:])
	}
	if len(argv) > 0 && argv[0] == "open" {
		return openArgs(argv[1:])
	}
	if len(argv) > 0 && argv[0] == "ping" {
		return ping()
	}
	if len(argv) > 0 && argv[0] == "shutdown" {
		return shutdown()
	}
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version {
		fmt.Println(app.Version)
		return 0
	}
	if configPath != "" {
		if st, err := os.Stat(config.Expand(configPath)); err != nil || !st.Mode().IsRegular() {
			fmt.Fprintf(os.Stderr, "config not found: %s\n", configPath)
			return 2
		}
	}
	cfg, err := config.New(configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	if *noAria2 {
		cfg.Update(func(data, _ map[string]any) { config.Section(data, "aria2")["managed"] = false })
	}
	switch {
	case *printConfig:
		raw, _ := json.MarshalIndent(cfg.Public(), "", "  ")
		fmt.Println(string(raw))
		return 0
	case *installNative:
		return installNativeHost(cfg, chromeIDs)
	case *installDesktop:
		return installDesktopEntry(cfg)
	case *installApp || *uninstallApp:
		return appEntries(*uninstallApp, !*noAutostart)
	case *printArgv:
		rpc := pyx.M(cfg.Get("aria2.rpc"))
		client := aria2.New(pyx.Str(rpc["host"]), int(pyx.IntOr(rpc["port"], 6800)), "", 0)
		sup := aria2.NewSupervisor(cfg, client, nil)
		args, err := sup.BuildArgv()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		fmt.Println(strings.Join(args, " \\\n  "))
		return 0
	}
	return serve(cfg)
}

func serve(cfg *config.Config) int {
	fmt.Println("Aria Download Manager " + app.Version)
	fmt.Println("  socket     " + ipc.SocketPathFor(cfg))
	fmt.Println("  config     " + cfg.Path)
	a := app.New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// SIGHUP is what a closing terminal sends; SIGTERM is systemd and
	// /api/restart. All of them get the full shutdown, so aria2c is never
	// left orphaned holding the RPC port.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	if err := a.Start(ctx); err != nil {
		var inUse *ipc.ErrSocketInUse
		if errors.As(err, &inUse) {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	<-sigs
	signal.Stop(sigs)
	cancel()
	a.Stop()
	return 0
}

func stateDir() string { return config.StateDir() }

func projectDir() string { return config.ProjectDir() }

var _ = filepath.Join
