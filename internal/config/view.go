package config

import (
	"math"
	"strconv"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// View is the config read as typed values: each field is what its readers
// have always made of the key, with the same default for a missing or null
// value and the same coercion of a mistyped one. Built once per change.
// Treat it, and the maps in it, as read-only.
type View struct {
	Socket           string // server.socket
	PollInterval     float64
	PollIntervalIdle float64
	Aria2            Aria2View
	History          HistoryView
	SlowMode         SlowModeView
	Torrent          TorrentView
	Remote           RemoteView
	FloatWindows     bool // desktop.float_windows
	QBit             QBitView
	Finish           FinishView
	VPN              VPNView
	Routing          RoutingView
	RulesEnabled     bool
	RulesSpeedSource string // "" when unset
	MediaMaxParallel int    // media.max_parallel
}

// Aria2View is aria2.*.
type Aria2View struct {
	Managed        bool
	Binary         string
	RestartOnExit  bool
	StopOnExit     bool
	StartupTimeout float64
	Host           string // rpc.host
	Port           int64  // rpc.port
	PortText       string // rpc.port as written
	Secret         string // rpc.secret
	SessionFile    string
	LogFile        string
	ExtraArgs      []string
	// Options are aria2c's own options, passed through as written.
	Options map[string]any
}

// Opt is an aria2 option as text, def when unset or empty.
func (a Aria2View) Opt(key, def string) string {
	if v := a.Options[key]; pyx.Truthy(v) {
		return pyx.Str(v)
	}
	return def
}

// Dir is the default download folder, "" when unset.
func (a Aria2View) Dir() string { return a.Opt("dir", "") }

// HistoryView is history.*.
type HistoryView struct {
	Enabled    bool
	File       string // "" when unset
	MaxEntries int
}

// SlowModeView is slow_mode.*.
type SlowModeView struct {
	Enabled       bool
	DownloadLimit string // as written, "" when unset
}

// TorrentView is torrent.*.
type TorrentView struct {
	DownloadOnly bool
	Engine       string
	// Queue is the queue limits by key (max_active...); a missing,
	// empty or invalid one reads 0.
	Queue map[string]int64
	// PieceOrder is piece_order: how qBittorrent fetches a new torrent's
	// pieces, one of PieceOrders ("together" when unset or unknown).
	PieceOrder string
	// StalledMinutes is stalled_to_back.minutes: how long a torrent may
	// download below StalledBelow before it goes to the back of the queue;
	// 0 = never.
	StalledMinutes float64
	// StalledBelow is stalled_to_back.below in bytes per second (1 KiB/s
	// when unset); StalledBelowText as written.
	StalledBelow     int64
	StalledBelowText string
}

// RemoteView is remote.* (the phone link).
type RemoteView struct {
	Enabled  bool
	AutoCopy bool
	// DeleteAfterCopy: a download copied back here is deleted from the phone.
	DeleteAfterCopy bool
	// PullMissing: finished phone downloads that are not here are looked for
	// in the background, and copied.
	PullMissing bool
	CopyDir     string // "" when unset
	Folder      string // "" when unset
	SendTo      string // trimmed
	Relay       string // trimmed
	RelayToken  string // trimmed
	Connections int64
	JoinPort    *int64 // nil when unset or not a number
	// Saved is the section as written, for the Settings page.
	Saved map[string]any
}

// QBitView is qbittorrent.*.
type QBitView struct {
	Managed        bool
	Binary         string
	Host           string
	Port           int64
	Username       string
	Password       string
	Profile        string
	RestartOnExit  bool
	StopOnExit     bool
	StartupTimeout float64
}

// FinishView is finish.*.
type FinishView struct {
	CountdownSeconds float64
	// Commands by action (shutdown, suspend); absent when unset or empty.
	Commands map[string][]string
}

// VPNView is vpn.*.
type VPNView struct {
	Enabled bool
	Folder  string // "" when unset
	Server  string // "" when unset
	Sites   []string
	Port    int64
	Binary  string
}

// RoutingView is routing.*.
type RoutingView struct {
	Enabled    bool
	Folders    map[string]any
	Extensions map[string]any
}

func trim(s string) string { return strings.TrimSpace(s) }

func orZero(v any) any {
	if !pyx.Truthy(v) {
		return 0
	}
	return v
}

// queueNumber: a queue limit as written; empty, negative or not a whole
// number reads 0.
func queueNumber(v any) int64 {
	s := strings.TrimSpace(pyx.Str(v))
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// View is the current typed view.
func (c *Config) View() *View {
	c.mu.RLock()
	v := c.view
	c.mu.RUnlock()
	if v != nil {
		return v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.view == nil {
		c.view = buildView(c.data)
	}
	return c.view
}

// text is a value as text, "" when unset or empty.
func text(v any) string {
	if !pyx.Truthy(v) {
		return ""
	}
	return pyx.Str(v)
}

func buildView(data map[string]any) *View {
	get := func(dotted string) (any, bool) { return pyx.Get(data, dotted) }
	or := func(dotted string, def any) any {
		v, ok := get(dotted)
		if !ok {
			return def
		}
		return v
	}
	str := func(dotted, def string) string {
		v := or(dotted, nil)
		if v == nil {
			return def
		}
		return pyx.Str(v)
	}
	boolean := func(dotted string, def bool) bool { return pyx.Truthy(or(dotted, def)) }
	float := func(dotted string, def float64) float64 { return pyx.FloatOr(or(dotted, def), def) }
	integer := func(dotted string, def int64) int64 { return pyx.IntOr(or(dotted, def), def) }
	strs := func(v any) []string {
		out := []string{}
		for _, x := range pyx.L(v) {
			out = append(out, pyx.Str(x))
		}
		return out
	}
	section := func(dotted string) map[string]any {
		m, _ := pyx.DeepCopy(or(dotted, nil)).(map[string]any)
		return m
	}

	v := &View{
		Socket:           str("server.socket", ""),
		PollInterval:     float("poll_interval", 1.0),
		PollIntervalIdle: float("poll_interval_idle", 5.0),
		FloatWindows:     boolean("desktop.float_windows", true),
		RulesEnabled:     boolean("rules_enabled", true),
		RulesSpeedSource: text(or("rules_speed_source", nil)),
	}
	portRaw, _ := get("aria2.rpc.port")
	options := section("aria2.options")
	if options == nil {
		options = map[string]any{}
	}
	v.Aria2 = Aria2View{
		Managed:        boolean("aria2.managed", true),
		Binary:         str("aria2.binary", "aria2c"),
		RestartOnExit:  boolean("aria2.restart_on_exit", true),
		StopOnExit:     boolean("aria2.stop_on_exit", true),
		StartupTimeout: float("aria2.startup_timeout", 20.0),
		Host:           str("aria2.rpc.host", "127.0.0.1"),
		Port:           integer("aria2.rpc.port", 6800),
		PortText:       pyx.Str(portRaw),
		Secret:         str("aria2.rpc.secret", ""),
		SessionFile:    str("aria2.session_file", ""),
		LogFile:        str("aria2.log_file", ""),
		ExtraArgs:      strs(or("aria2.extra_args", nil)),
		Options:        options,
	}

	maxEntries := pyx.IntOr(orZero(or("history.max_entries", 2000)), 0)
	if maxEntries < 0 {
		maxEntries = 0
	}
	v.History = HistoryView{Enabled: boolean("history.enabled", true),
		File: text(or("history.file", nil)), MaxEntries: int(maxEntries)}

	v.SlowMode = SlowModeView{Enabled: boolean("slow_mode.enabled", false),
		DownloadLimit: text(or("slow_mode.download_limit", nil))}

	v.Torrent = TorrentView{DownloadOnly: boolean("torrent.download_only", false),
		Engine: str("torrent.engine", "auto"), Queue: map[string]int64{},
		PieceOrder: str("torrent.piece_order", PieceTogether), StalledMinutes: float("torrent.stalled_to_back.minutes", 0),
		StalledBelowText: str("torrent.stalled_to_back.below", "1K")}
	if !contains(PieceOrders, v.Torrent.PieceOrder) {
		v.Torrent.PieceOrder = PieceTogether
	}
	if v.Torrent.StalledMinutes < 0 {
		v.Torrent.StalledMinutes = 0
	}
	if v.Torrent.StalledBelow = ParseSpeed(v.Torrent.StalledBelowText); v.Torrent.StalledBelow <= 0 {
		v.Torrent.StalledBelow, v.Torrent.StalledBelowText = 1024, "1K"
	}
	if t, ok := or("torrent", nil).(map[string]any); ok {
		for _, name := range TorrentQueueKeys {
			if x, has := t[name]; has {
				v.Torrent.Queue[name] = queueNumber(x)
			}
		}
	}

	remote, _ := or("remote", nil).(map[string]any)
	setting := func(key string, def any) any {
		if remote == nil {
			return def
		}
		if x, ok := remote[key]; ok {
			return x
		}
		return def
	}
	conns := setting("connections", int64(8))
	if !pyx.Truthy(conns) {
		conns = int64(8)
	}
	v.Remote = RemoteView{
		Enabled:         pyx.Truthy(setting("enabled", true)),
		AutoCopy:        pyx.Truthy(setting("auto_copy", true)),
		DeleteAfterCopy: pyx.Truthy(setting("delete_after_copy", false)),
		PullMissing:     pyx.Truthy(setting("pull_missing", false)),
		CopyDir:         text(setting("copy_dir", "")),
		Folder:          text(setting("folder", "")),
		SendTo:          trim(text(setting("send_to", ""))),
		Relay:           trim(text(setting("relay", ""))),
		RelayToken:      trim(text(setting("relay_token", ""))),
		Connections:     pyx.IntOr(conns, 8),
		Saved:           section("remote"),
	}
	if jp := setting("join_port", nil); pyx.Truthy(jp) {
		if n := pyx.IntOr(jp, math.MinInt64); n != math.MinInt64 {
			v.Remote.JoinPort = &n
		}
	}

	v.QBit = QBitView{
		Managed:        boolean("qbittorrent.managed", true),
		Binary:         str("qbittorrent.binary", "qbittorrent-nox"),
		Host:           str("qbittorrent.host", "127.0.0.1"),
		Port:           integer("qbittorrent.port", 8089),
		Username:       text(or("qbittorrent.username", "")),
		Password:       text(or("qbittorrent.password", "")),
		Profile:        str("qbittorrent.profile", ""),
		RestartOnExit:  boolean("qbittorrent.restart_on_exit", true),
		StopOnExit:     boolean("qbittorrent.stop_on_exit", true),
		StartupTimeout: float("qbittorrent.startup_timeout", 30),
	}

	v.Finish = FinishView{CountdownSeconds: float("finish.countdown_seconds", 60), Commands: map[string][]string{}}
	for _, action := range []string{"shutdown", "suspend"} {
		if l := strs(or("finish."+action+"_command", nil)); len(l) > 0 {
			v.Finish.Commands[action] = l
		}
	}

	sites := []string{}
	for _, x := range pyx.L(or("vpn.sites", []any{})) {
		sites = append(sites, pyx.Str(x))
	}
	v.VPN = VPNView{
		Enabled: boolean("vpn.enabled", false),
		Folder:  text(or("vpn.folder", nil)),
		Server:  text(or("vpn.server", nil)),
		Sites:   sites,
		Port:    integer("vpn.port", 25345),
		Binary:  pyx.Str(or("vpn.binary", "wireproxy")),
	}

	v.Routing = RoutingView{Enabled: boolean("routing.enabled", false),
		Folders: pyx.M(section("routing.folders")), Extensions: pyx.M(section("routing.extensions"))}

	maxPar := or("media.max_parallel", int64(2))
	if !pyx.Truthy(maxPar) {
		maxPar = int64(2)
	}
	v.MediaMaxParallel = int(pyx.IntOr(maxPar, 2))
	return v
}
