package qbt

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/limits"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// EventFunc logs to the manager's events.
type EventFunc func(level, msg string, extra map[string]any)

// Supervisor runs qbittorrent-nox (qbittorrent.managed) or attaches to one.
type Supervisor struct {
	cfg     *config.Config
	client  *Client
	onEvent EventFunc
	onReady func(ctx context.Context) error

	mu        sync.Mutex
	proc      *exec.Cmd
	procDone  chan struct{}
	procCode  int
	adopted   bool
	version   string
	ready     bool
	lastError string
	restarts  int
	stopping  bool
	cancelMon context.CancelFunc
}

// Managed is qbittorrent.managed.
func (s *Supervisor) Managed() bool { return s.cfg.Bool("qbittorrent.managed", true) }

// Binary is qbittorrent-nox's path, or "".
func (s *Supervisor) Binary() string {
	name := s.cfg.Str("qbittorrent.binary", "qbittorrent-nox")
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	if st, err := os.Stat(name); err == nil && st.Mode().IsRegular() {
		return name
	}
	return ""
}

// Wanted: should torrents go to qBittorrent at all?
func (s *Supervisor) Wanted() bool {
	engine := strings.ToLower(s.cfg.Str("torrent.engine", "auto"))
	if engine == "aria2" {
		return false
	}
	if engine == "qbittorrent" || !s.Managed() {
		return true
	}
	return s.Binary() != "" // auto: whenever it is installed
}

// Profile folder.
func (s *Supervisor) Profile() string { return config.Expand(s.cfg.Str("qbittorrent.profile", "")) }

// Ready reports whether the Web API answers.
func (s *Supervisor) Ready() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.ready }

func (s *Supervisor) running() bool {
	if s.procDone == nil {
		return false
	}
	select {
	case <-s.procDone:
		return false
	default:
		return true
	}
}

// PID of the qbittorrent-nox started here, or 0.
func (s *Supervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc == nil || s.proc.Process == nil {
		return 0
	}
	return s.proc.Process.Pid
}

// Status for the snapshot.
func (s *Supervisor) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pid any
	if s.proc != nil && s.running() {
		pid = s.proc.Process.Pid
	}
	return map[string]any{"wanted": s.Wanted(), "managed": s.Managed(), "running": s.ready,
		"adopted": s.adopted, "pid": pid, "version": s.version, "url": s.client.URL(),
		"restarts": s.restarts, "last_error": s.lastError}
}

// SetLastError records a failure.
func (s *Supervisor) SetLastError(msg string) { s.mu.Lock(); s.lastError = msg; s.mu.Unlock() }

func (s *Supervisor) port() int64 { return s.cfg.Int("qbittorrent.port", 8089) }

func (s *Supervisor) writeProfile() error {
	conf := filepath.Join(s.Profile(), "qBittorrent", "config", "qBittorrent.conf")
	return EnsureINI(conf, []string{"LegalNotice", "Preferences"}, map[string][][2]string{
		// 4.x waits on stdin for this otherwise; 5.x reads the same key.
		"LegalNotice": {{"Accepted", "true"}},
		"Preferences": {
			{`WebUI\Address`, s.cfg.Str("qbittorrent.host", "127.0.0.1")},
			{`WebUI\Port`, strconv.FormatInt(s.port(), 10)},
			// Only on localhost, the same trust boundary as aria2's RPC.
			{`WebUI\LocalHostAuth`, "false"},
		},
	})
}

func (s *Supervisor) probe() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := s.client.Version(ctx)
	if err != nil {
		return false
	}
	s.mu.Lock()
	s.version = v
	s.mu.Unlock()
	return true
}

func (s *Supervisor) startupTimeout() time.Duration {
	return time.Duration(s.cfg.Float("qbittorrent.startup_timeout", 30) * float64(time.Second))
}

// Start adopts, attaches to or spawns qBittorrent.
func (s *Supervisor) Start(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = false
	s.mu.Unlock()
	if !s.Wanted() {
		return nil
	}
	timeout := s.startupTimeout()
	switch {
	case !s.Managed():
		if err := s.waitReady(ctx, timeout); err != nil {
			return err
		}
		s.onEvent("info", "Attached to qBittorrent "+s.version+" for torrents", nil)
	case s.probe():
		s.mu.Lock()
		s.adopted = true
		s.mu.Unlock()
		s.onEvent("info", fmt.Sprintf("Adopted the qBittorrent %s already running on port %d", s.version, s.client.Port), nil)
	default:
		bin := s.Binary()
		if bin == "" {
			return &Error{Message: "qbittorrent-nox not found. Install it (Arch: sudo pacman -S qbittorrent-nox) or set torrent.engine: aria2"}
		}
		if err := s.writeProfile(); err != nil {
			return err
		}
		// One that cannot bind its port is stopped and started again.
		for attempt := 0; attempt < 3; attempt++ {
			err := s.spawn(bin)
			if err == nil {
				err = s.waitReady(ctx, timeout)
			}
			if err == nil {
				break
			}
			var qe *Error
			if !errors.As(err, &qe) || attempt == 2 {
				return err
			}
			time.Sleep(time.Second)
		}
		s.mu.Lock()
		pid := "?"
		if s.proc != nil {
			pid = strconv.Itoa(s.proc.Process.Pid)
		}
		v := s.version
		mctx, cancel := context.WithCancel(context.Background())
		s.cancelMon = cancel
		s.mu.Unlock()
		s.onEvent("info", fmt.Sprintf("qBittorrent %s ready for torrents (pid %s)", v, pid), nil)
		go s.monitor(mctx)
	}
	s.becameReady(ctx)
	return nil
}

func (s *Supervisor) becameReady(ctx context.Context) {
	s.mu.Lock()
	s.ready = true
	s.lastError = ""
	s.mu.Unlock()
	if s.onReady != nil {
		if err := s.onReady(ctx); err != nil {
			s.onEvent("warn", "Could not apply settings to qBittorrent: "+err.Error(), nil)
		}
	}
}

// portFree waits until nothing answers on the Web UI port.
func (s *Supervisor) portFree(seconds float64) bool {
	deadline := time.Now().Add(time.Duration(seconds * float64(time.Second)))
	addr := net.JoinHostPort(s.client.Host, strconv.Itoa(s.client.Port))
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return true
		}
		c.Close()
		time.Sleep(300 * time.Millisecond)
	}
	return false
}

func (s *Supervisor) spawn(bin string) error {
	// A qBittorrent still shutting down holds the port.
	s.portFree(15)
	cmd := exec.Command(bin, "--profile="+s.Profile(), fmt.Sprintf("--webui-port=%d", s.port()))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	s.mu.Lock()
	s.proc, s.procDone = cmd, done
	s.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		s.drain(cmd, stderr)
		close(drained)
	}()
	go func() {
		<-drained
		err := cmd.Wait()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = -int(ws.Signal())
			} else {
				code = ee.ExitCode()
			}
		} else if err != nil {
			code = -1
		}
		s.mu.Lock()
		s.procCode = code
		s.mu.Unlock()
		close(done)
	}()
	return nil
}

func (s *Supervisor) drain(cmd *exec.Cmd, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \t\r")
		if line == "" {
			continue
		}
		s.SetLastError(line)
		s.onEvent("warn", line, map[string]any{"source": "qbittorrent"})
		// Running without its Web UI is no use: stop it, to be started again.
		if strings.Contains(line, "Unable to bind") {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	}
}

func (s *Supervisor) waitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		s.mu.Lock()
		exited, code, le := false, 0, s.lastError
		if s.procDone != nil {
			select {
			case <-s.procDone:
				exited, code = true, s.procCode
			default:
			}
		}
		s.mu.Unlock()
		if exited {
			msg := fmt.Sprintf("qbittorrent-nox exited during startup (code %d)", code)
			if le != "" {
				msg += ": " + le
			}
			return &Error{Message: msg}
		}
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		v, err := s.client.Version(c)
		cancel()
		if err == nil {
			s.mu.Lock()
			s.version = v
			s.mu.Unlock()
			return nil
		}
		var qe *Error
		if errors.As(err, &qe) && qe.Status == 403 && s.client.Username != "" {
			if lerr := s.client.Login(ctx); lerr != nil {
				return lerr
			}
			continue
		}
		last = err
		time.Sleep(300 * time.Millisecond)
	}
	return &Error{Message: fmt.Sprintf("qBittorrent Web API at %s not reachable: %v", s.client.URL(), last)}
}

func (s *Supervisor) monitor(ctx context.Context) {
	backoff := 1.0
	for {
		s.mu.Lock()
		done, stopping := s.procDone, s.stopping
		s.mu.Unlock()
		if stopping || done == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return
		}
		s.ready = false
		s.lastError = fmt.Sprintf("qbittorrent-nox exited with code %d", s.procCode)
		msg := s.lastError
		s.mu.Unlock()
		s.onEvent("error", msg, nil)
		if !s.cfg.Bool("qbittorrent.restart_on_exit", true) {
			return
		}
		s.mu.Lock()
		s.restarts++
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(backoff * float64(time.Second))):
		}
		backoff = math.Min(backoff*2, 30)
		bin := s.Binary()
		if bin == "" {
			bin = "qbittorrent-nox"
		}
		err := s.spawn(bin)
		if err == nil {
			err = s.waitReady(ctx, s.startupTimeout())
		}
		if err != nil {
			s.onEvent("error", "qBittorrent restart failed: "+err.Error(), nil)
			continue
		}
		s.mu.Lock()
		pid := s.proc.Process.Pid
		s.mu.Unlock()
		s.onEvent("info", fmt.Sprintf("qBittorrent restarted (pid %d)", pid), nil)
		backoff = 1
		s.becameReady(ctx)
	}
}

// Stop shuts down an instance the manager owns (qbittorrent.stop_on_exit).
func (s *Supervisor) Stop() {
	s.mu.Lock()
	s.stopping = true
	if s.cancelMon != nil {
		s.cancelMon()
		s.cancelMon = nil
	}
	owned := s.Managed() && (s.proc != nil || s.adopted)
	proc, done := s.proc, s.procDone
	s.mu.Unlock()
	if owned && s.cfg.Bool("qbittorrent.stop_on_exit", true) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_ = s.client.Shutdown(ctx)
		cancel()
		if proc != nil && done != nil {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = proc.Process.Signal(syscall.SIGTERM)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
			}
		}
	}
	s.mu.Lock()
	s.ready, s.proc, s.procDone, s.adopted = false, nil, nil, false
	s.mu.Unlock()
	s.client.Close()
}

// ---- the engine -----------------------------------------------------------

// Engine is what the API and the poller talk to.
type Engine struct {
	cfg        *config.Config
	onEvent    EventFunc
	Client     *Client
	Supervisor *Supervisor

	mu         sync.Mutex
	gate       aria2.Gate
	fileCounts map[string]int
	stopping   map[string]bool
	failStreak int
	// PrepareTorrent is the manager's folder sorting: (options, torrent) -> options.
	PrepareTorrent func(options map[string]any, data []byte) map[string]any
}

// NewEngine wires the engine.
func NewEngine(cfg *config.Config, onEvent EventFunc) *Engine {
	e := &Engine{cfg: cfg, onEvent: onEvent, fileCounts: map[string]int{}, stopping: map[string]bool{}}
	e.Client = NewClient(cfg.Str("qbittorrent.host", "127.0.0.1"), int(cfg.Int("qbittorrent.port", 8089)),
		strOrEmpty(cfg.GetOr("qbittorrent.username", "")), strOrEmpty(cfg.GetOr("qbittorrent.password", "")))
	e.Supervisor = &Supervisor{cfg: cfg, client: e.Client, onEvent: onEvent, onReady: e.ApplySettings}
	return e
}

func strOrEmpty(v any) string {
	if !pyx.Truthy(v) {
		return ""
	}
	return pyx.Str(v)
}

// SetSessionGate binds the session pause.
func (e *Engine) SetSessionGate(g aria2.Gate) { e.mu.Lock(); e.gate = g; e.mu.Unlock() }

func (e *Engine) halted() aria2.Gate {
	e.mu.Lock()
	g := e.gate
	e.mu.Unlock()
	if g != nil && g.Paused() {
		return g
	}
	return nil
}

// Ready: the Web API answers.
func (e *Engine) Ready() bool { return e.Supervisor.Ready() }

// Start it (failure only logs: torrents then go to aria2c).
func (e *Engine) Start(ctx context.Context) {
	if !e.Supervisor.Wanted() {
		return
	}
	if err := e.Supervisor.Start(ctx); err != nil {
		e.Supervisor.SetLastError(err.Error())
		e.onEvent("error", "qBittorrent unavailable, torrents go to aria2c: "+err.Error(), nil)
	}
}

// Stop it.
func (e *Engine) Stop() { e.Supervisor.Stop() }

// PublicState for the snapshot.
func (e *Engine) PublicState() map[string]any { return e.Supervisor.Status() }

// DownloadOnly is torrent.download_only.
func (e *Engine) DownloadOnly() bool { return e.cfg.Bool("torrent.download_only", false) }

func (e *Engine) configured(key string) string {
	v := pyx.M(e.cfg.Get("aria2.options"))[key]
	if !pyx.Truthy(v) {
		return "0"
	}
	return pyx.Str(v)
}

// ApplySettings brings qBittorrent's preferences in line with the manager's.
func (e *Engine) ApplySettings(ctx context.Context) error {
	prefs := map[string]any{"dl_limit": ParseSpeed(limits.LiveLimit(e.cfg))}
	if folder := e.cfg.GetOr("aria2.options.dir", ""); pyx.Truthy(folder) {
		prefs["save_path"] = pyx.Str(pyx.Stringify(folder))
	}
	for k, v := range e.seedingPrefs() {
		prefs[k] = v
	}
	for k, v := range e.queuePrefs() {
		prefs[k] = v
	}
	return e.Client.SetPreferences(ctx, prefs)
}

func (e *Engine) queueValue(name string) int64 {
	t, ok := e.cfg.GetOr("torrent", nil).(map[string]any)
	if !ok {
		return 0
	}
	v, has := t[name]
	if !has {
		return 0
	}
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

// QueueOptionsMap is the queue limits as the settings UIs see them.
func (e *Engine) QueueOptionsMap() map[string]any {
	out := map[string]any{}
	for _, q := range QueueOptions {
		out[q.Key] = strconv.FormatInt(e.queueValue(q.Name), 10)
	}
	return out
}

func (e *Engine) queuePrefs() map[string]any {
	// dont_count_slow_torrents off: otherwise more than the limit can be active.
	prefs := map[string]any{"queueing_enabled": true, "dont_count_slow_torrents": false}
	for _, q := range QueueOptions {
		n := e.queueValue(q.Name)
		if n <= 0 {
			n = -1
		}
		prefs[q.Pref] = n
	}
	return prefs
}

// SetQueueLimits saves the queue limits found in options and applies them.
func (e *Engine) SetQueueLimits(ctx context.Context, options map[string]any) (map[string]any, error) {
	taken := map[string]any{}
	out := map[string]any{}
	for _, q := range QueueOptions {
		v, ok := options[q.Key]
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(pyx.Str(v)), 10, 64)
		if err != nil {
			return nil, &ValueError{fmt.Sprintf("%s: not a whole number: %s", q.Key, pyRepr(v))}
		}
		if n < 0 {
			return nil, &ValueError{fmt.Sprintf("%s: must be 0 (unlimited) or more", q.Key)}
		}
		taken[q.Name] = n
		out[q.Key] = strconv.FormatInt(n, 10)
	}
	if len(taken) == 0 {
		return map[string]any{}, nil
	}
	e.cfg.SetSaved("torrent", taken)
	if err := e.cfg.Save(); err != nil {
		return nil, err
	}
	if e.Ready() {
		if err := e.Client.SetPreferences(ctx, e.queuePrefs()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func pyRepr(v any) string {
	if s, ok := v.(string); ok {
		return "'" + s + "'"
	}
	return pyx.Str(v)
}

func (e *Engine) seedRatio() float64 {
	f, _ := pyx.Float(e.configured("seed-ratio"))
	return f
}

func (e *Engine) seedingPrefs() map[string]any {
	if e.DownloadOnly() {
		return map[string]any{"max_ratio_enabled": true, "max_ratio": 0,
			"max_seeding_time_enabled": true, "max_seeding_time": 0,
			"max_ratio_act": 0, "up_limit": UploadFloor}
	}
	ratio := e.seedRatio()
	maxRatio := any(-1)
	if ratio > 0 {
		maxRatio = ratio
	}
	return map[string]any{"max_ratio_enabled": ratio > 0, "max_ratio": maxRatio,
		"max_seeding_time_enabled": false, "max_ratio_act": 0,
		"up_limit": ParseSpeed(e.configured("max-overall-upload-limit"))}
}

// SetGlobalLimits applies global option edits that concern qBittorrent.
func (e *Engine) SetGlobalLimits(ctx context.Context, options map[string]any) error {
	prefs := map[string]any{}
	if v, ok := options["max-overall-download-limit"]; ok && !limits.SlowEnabled(e.cfg) {
		prefs["dl_limit"] = ParseSpeed(v)
	}
	if v, ok := options["max-overall-upload-limit"]; ok && !e.DownloadOnly() {
		prefs["up_limit"] = ParseSpeed(v)
	}
	if v, ok := options["dir"]; ok {
		prefs["save_path"] = pyx.Str(v)
	}
	if _, ok := options["seed-ratio"]; ok && !e.DownloadOnly() {
		for k, v := range e.seedingPrefs() {
			prefs[k] = v
		}
	}
	if len(prefs) > 0 && e.Ready() {
		return e.Client.SetPreferences(ctx, prefs)
	}
	return nil
}

// ApplyDownloadLimit: slow mode's, or the normal one.
func (e *Engine) ApplyDownloadLimit(ctx context.Context) error {
	if e.Ready() {
		return e.Client.SetPreferences(ctx, map[string]any{"dl_limit": ParseSpeed(limits.LiveLimit(e.cfg))})
	}
	return nil
}

// SetDownloadOnly re-applies the seeding preferences.
func (e *Engine) SetDownloadOnly(ctx context.Context) error {
	e.mu.Lock()
	e.stopping = map[string]bool{}
	e.mu.Unlock()
	if e.Ready() {
		return e.Client.SetPreferences(ctx, e.seedingPrefs())
	}
	return nil
}

func get(m map[string]any, k string, def any) any {
	if v, ok := m[k]; ok {
		return v
	}
	return def
}

func n(v any) int64 { return pyx.IntOr(v, 0) }

func optStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func stampPtr(v any) *int64 {
	if x, ok := stamp(v).(int64); ok {
		return &x
	}
	return nil
}

// Row shapes a torrent like an aria2 row.
func (e *Engine) Row(t map[string]any) *state.Row {
	h := strings.ToLower(pyx.StrOr(t["hash"], ""))
	st := pyx.StrOr(t["state"], "")
	status := StatusOf(st)
	total, done, speed, eta := n(t["size"]), n(t["completed"]), n(t["dlspeed"]), n(t["eta"])
	ratioLimit := pyx.FloatOr(get(t, "ratio_limit", -2), -2)
	timeLimit := pyx.IntOr(get(t, "seeding_time_limit", -2), -2)
	var downloadOnly bool
	if ratioLimit == -2 && timeLimit == -2 {
		downloadOnly = e.DownloadOnly()
	} else {
		downloadOnly = ratioLimit == 0 && timeLimit == 0
	}
	var errMsg, errCode *string
	switch st {
	case "missingFiles":
		errMsg = state.Ptr("The torrent's files are missing")
	case "error":
		errMsg = state.Ptr("qBittorrent reported an I/O error (see its log)")
	}
	if errMsg != nil {
		errCode = state.Ptr("qbittorrent")
	}
	progress := 0.0
	if total != 0 {
		progress = pyx.Round(float64(done)/float64(total)*100, 2)
	}
	var etaOut *int64
	if speed > 0 && eta > 0 && eta < ETAInfinite {
		etaOut = &eta
	}
	name := strOrEmpty(t["name"])
	if name == "" {
		name = h
	}
	e.mu.Lock()
	files := e.fileCounts[h]
	e.mu.Unlock()
	row := &state.Row{
		GID: GIDFor(h), Engine: EngineName, Status: status, Name: name,
		IsMetadata: Metadata[st], Total: total, Completed: done, Uploaded: n(t["uploaded"]),
		Progress: progress, DownloadSpeed: speed, UploadSpeed: n(t["upspeed"]),
		Connections: n(t["num_seeds"]) + n(t["num_leechs"]), NumSeeders: n(t["num_seeds"]),
		Seeder: Seeding[st] || st == "queuedUP", Dir: pyx.StrOr(get(t, "save_path", ""), ""), ETA: etaOut,
		NumFiles: files, IsTorrent: true, InfoHash: h,
		ErrorCode: errCode, ErrorMessage: errMsg, FollowedBy: []string{},
		Path: strOrEmpty(t["content_path"]), FirstURI: strOrEmpty(t["magnet_uri"]),
		QBit: &state.QBitInfo{
			DownloadOnly: downloadOnly, Sequential: pyx.Truthy(t["seq_dl"]),
			FirstLastPiece: pyx.Truthy(t["f_l_piece_prio"]), State: st,
			AddedOn: stampPtr(t["added_on"]), CompletedOn: stampPtr(t["completion_on"]),
		},
	}
	if prio := n(t["priority"]); status == "waiting" && prio > 0 {
		row.QueuePosition = state.Ptr(prio - 1)
	}
	return row
}

// Poll returns rows plus transfer totals; ok=false while qBittorrent is down.
func (e *Engine) Poll(ctx context.Context) ([]*state.Row, map[string]any, bool) {
	if !e.Ready() {
		return nil, nil, false
	}
	var torrents []any
	var transfer map[string]any
	var err1, err2 error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); torrents, err1 = e.Client.Torrents(ctx, nil) }()
	go func() { defer wg.Done(); transfer, err2 = e.Client.Transfer(ctx) }()
	wg.Wait()
	if err := errors.Join(err1, err2); err != nil {
		e.mu.Lock()
		e.failStreak++
		fs := e.failStreak
		e.mu.Unlock()
		if fs == 1 || fs == 5 || fs%30 == 0 {
			first := err1
			if first == nil {
				first = err2
			}
			e.onEvent("error", "qBittorrent poll failed: "+first.Error(), nil)
		}
		return nil, nil, false
	}
	e.mu.Lock()
	e.failStreak = 0
	var unknown []string
	for _, raw := range torrents {
		t := pyx.M(raw)
		h := strings.ToLower(pyx.StrOr(t["hash"], ""))
		if _, ok := e.fileCounts[h]; !ok && !Metadata[pyx.StrOr(t["state"], "")] && n(t["total_size"]) > 0 {
			unknown = append(unknown, h)
		}
	}
	e.mu.Unlock()
	if len(unknown) > 20 {
		unknown = unknown[:20]
	}
	var wg2 sync.WaitGroup
	for _, h := range unknown {
		wg2.Add(1)
		go func(h string) {
			defer wg2.Done()
			if files, err := e.Client.Files(ctx, h); err == nil && len(files) > 0 {
				e.mu.Lock()
				e.fileCounts[h] = len(files)
				e.mu.Unlock()
			}
		}(h)
	}
	wg2.Wait()
	live := map[string]bool{}
	for _, raw := range torrents {
		live[strings.ToLower(pyx.StrOr(pyx.M(raw)["hash"], ""))] = true
	}
	e.mu.Lock()
	for h := range e.fileCounts {
		if !live[h] {
			delete(e.fileCounts, h)
		}
	}
	e.mu.Unlock()
	rows := make([]*state.Row, 0, len(torrents))
	for _, raw := range torrents {
		rows = append(rows, e.Row(pyx.M(raw)))
	}
	e.stopSeeders(rows)
	return rows, transfer, true
}

// stopSeeders stops a download-only torrent found seeding.
func (e *Engine) stopSeeders(rows []*state.Row) {
	live := map[string]bool{}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, row := range rows {
		h := row.InfoHash
		live[h] = true
		if !(row.QBit.DownloadOnly && row.Seeder && !e.stopping[h]) {
			continue
		}
		e.stopping[h] = true
		go e.stopSeeding(h, row.Name)
	}
	for h := range e.stopping {
		if !live[h] {
			delete(e.stopping, h)
		}
	}
}

func (e *Engine) stopSeeding(h, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := e.Client.Stop(ctx, []string{h}); err != nil {
		e.mu.Lock()
		delete(e.stopping, h)
		e.mu.Unlock()
		e.onEvent("error", fmt.Sprintf("Could not stop seeding %s: %s", name, err.Error()), map[string]any{"gid": GIDFor(h)})
		return
	}
	e.onEvent("info", fmt.Sprintf("Stopped seeding %s (download only)", name), map[string]any{"gid": GIDFor(h)})
}

// ---- adding -----------------------------------------------------------------

func (e *Engine) addFields(options map[string]any, paused bool) [][2]string {
	var f [][2]string
	add := func(k, v string) { f = append(f, [2]string{k, v}) }
	if pyx.Truthy(options["dir"]) {
		add("savepath", pyx.Str(options["dir"]))
	}
	if pyx.Truthy(options["out"]) {
		add("rename", filepath.Base(pyx.Str(options["out"])))
	}
	if pyx.Truthy(options["max-download-limit"]) {
		add("dlLimit", strconv.FormatInt(ParseSpeed(options["max-download-limit"]), 10))
	}
	wanted, has := options["download-only"]
	has = has && wanted != nil
	dOnly := e.DownloadOnly()
	if has {
		dOnly = limits.Truthy(wanted)
	}
	switch {
	case dOnly:
		add("ratioLimit", "0")
		add("seedingTimeLimit", "0")
		add("upLimit", strconv.Itoa(UploadFloor))
	case has:
		// Explicitly allowed to seed while the global setting says otherwise.
		ratio := "-1"
		if r := e.seedRatio(); r > 0 {
			ratio = pyx.FloatRepr(r)
		}
		add("ratioLimit", ratio)
		add("seedingTimeLimit", "-1")
	case pyx.Truthy(options["max-upload-limit"]):
		add("upLimit", strconv.FormatInt(ParseSpeed(options["max-upload-limit"]), 10))
	}
	if limits.Truthy(get(options, Sequential, "")) {
		add("sequentialDownload", "true")
	}
	if limits.Truthy(get(options, FirstLast, "")) {
		add("firstLastPiecePrio", "true")
	}
	if paused || limits.Truthy(get(options, "pause", "")) {
		add("paused", "true")
		add("stopped", "true")
	} else if limits.Truthy(get(options, "pause-metadata", "")) {
		// Fetch the file list, then wait for the user's choice.
		add("stopCondition", "MetadataReceived")
	}
	return f
}

func (e *Engine) existing(ctx context.Context, h string) bool {
	l, err := e.Client.Torrents(ctx, []string{h})
	return err == nil && len(l) > 0
}

// AddMagnet adds a magnet; one already there is reported via *existing.
func (e *Engine) AddMagnet(ctx context.Context, uri string, options map[string]any, paused bool, existing *[]string) (string, error) {
	h := MagnetHash(uri)
	if h != "" && e.existing(ctx, h) {
		e.onEvent("info", "That torrent is already in qBittorrent", map[string]any{"gid": GIDFor(h)})
		if existing != nil {
			*existing = append(*existing, GIDFor(h))
		}
		return GIDFor(h), nil
	}
	gate := e.halted()
	fields := append([][2]string{{"urls", uri}}, e.addFields(options, paused || gate != nil)...)
	if err := e.Client.Add(ctx, fields, nil, ""); err != nil {
		return "", err
	}
	if h == "" {
		return "", &Error{Message: "added to qBittorrent, but the magnet has no info hash to track it by"}
	}
	if gate != nil && !paused {
		gate.Hold(GIDFor(h))
	}
	return GIDFor(h), nil
}

// AddTorrent adds a .torrent; one already there is reported via *existing.
func (e *Engine) AddTorrent(ctx context.Context, data []byte, options map[string]any, paused bool, filename string, existing *[]string) (string, error) {
	h, err := TorrentHash(data)
	if err != nil {
		return "", err
	}
	if e.existing(ctx, h) {
		e.onEvent("info", "That torrent is already in qBittorrent", map[string]any{"gid": GIDFor(h)})
		if existing != nil {
			*existing = append(*existing, GIDFor(h))
		}
		return GIDFor(h), nil
	}
	// A .torrent already has its file list: "wait for my choice" is a stop.
	paused = paused || limits.Truthy(get(options, "pause-metadata", ""))
	if e.PrepareTorrent != nil {
		options = e.PrepareTorrent(pyx.CopyShallow(options), data)
	}
	gate := e.halted()
	if filename == "" {
		filename = h + ".torrent"
	}
	if err := e.Client.Add(ctx, e.addFields(options, paused || gate != nil), data, filename); err != nil {
		return "", err
	}
	if gate != nil && !paused {
		gate.Hold(GIDFor(h))
	}
	return GIDFor(h), nil
}

// FetchTorrent fetches a .torrent link with the browser's headers; nil if it is not one.
func FetchTorrent(ctx context.Context, rawURL string, headers map[string]string) []byte {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil || !LooksLikeTorrent(data) {
		return nil
	}
	return data
}

// ---- per torrent ----------------------------------------------------------

func (e *Engine) info(ctx context.Context, h string) (map[string]any, error) {
	found, err := e.Client.Torrents(ctx, []string{h})
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, &Error{fmt.Sprintf("no torrent %s in qBittorrent", h), 404}
	}
	return pyx.M(found[0]), nil
}

var trackerStatus = map[int64]string{0: "disabled", 1: "not contacted", 2: "working", 3: "updating", 4: "not working"}

// Detail is a torrent's detail, shaped like aria2's.
func (e *Engine) Detail(ctx context.Context, gid string) (map[string]any, error) {
	h := HashOf(gid)
	t, err := e.info(ctx, h)
	if err != nil {
		return nil, err
	}
	var props, peers map[string]any
	var files, trackers, pieces []any
	var wg sync.WaitGroup
	wg.Add(5)
	go func() { defer wg.Done(); props, _ = e.Client.Properties(ctx, h) }()
	go func() { defer wg.Done(); files, _ = e.Client.Files(ctx, h) }()
	go func() { defer wg.Done(); trackers, _ = e.Client.Trackers(ctx, h) }()
	go func() { defer wg.Done(); peers, _ = e.Client.Peers(ctx, h) }()
	go func() { defer wg.Done(); pieces, _ = e.Client.PieceStates(ctx, h) }()
	wg.Wait()
	if props == nil {
		props = map[string]any{}
	}
	row := e.Row(t)
	savePath := strOrEmpty(t["save_path"])
	s := func(v any) string { return pyx.Str(v) }
	numPieces := props["pieces_num"]
	if !pyx.Truthy(numPieces) {
		numPieces = len(pieces)
	}
	pieceSize := props["piece_size"]
	if !pyx.Truthy(pieceSize) {
		pieceSize = 0
	}
	fileRows := []any{}
	for i, raw := range files {
		f := pyx.M(raw)
		size := n(f["size"])
		prio := n(f["priority"])
		sel := "false"
		if prio > 0 {
			sel = "true"
		}
		fileRows = append(fileRows, map[string]any{
			"index": strconv.Itoa(i + 1), "path": filepath.Join(savePath, pyx.StrOr(f["name"], "")),
			"length":          strconv.FormatInt(size, 10),
			"completedLength": strconv.FormatInt(int64(float64(size)*pyx.FloatOr(f["progress"], 0)), 10),
			"selected":        sel, "priority": FromQBPriority(prio), "waitingForTier": false,
			"availability": f["availability"],
		})
	}
	uris := []any{}
	for _, raw := range trackers {
		tr := pyx.M(raw)
		u := pyx.StrOr(tr["url"], "")
		if strings.HasPrefix(u, "** [") {
			continue
		}
		st := tr["msg"]
		if !pyx.Truthy(st) {
			st = trackerStatus[pyx.IntOr(tr["status"], -1)]
		}
		uris = append(uris, map[string]any{"uri": u, "status": st})
	}
	peerRows := []map[string]any{}
	for _, raw := range peers {
		p := pyx.M(raw)
		seeder := "false"
		if pyx.FloatOr(p["progress"], 0) >= 1 {
			seeder = "true"
		}
		peerRows = append(peerRows, map[string]any{"ip": get(p, "ip", ""), "port": get(p, "port", 0),
			"client": get(p, "client", ""), "downloadSpeed": strconv.FormatInt(n(p["dl_speed"]), 10),
			"uploadSpeed": strconv.FormatInt(n(p["up_speed"]), 10), "seeder": seeder, "progress": p["progress"]})
	}
	sort.SliceStable(peerRows, func(i, j int) bool {
		return pyx.IntOr(peerRows[i]["downloadSpeed"], 0) > pyx.IntOr(peerRows[j]["downloadSpeed"], 0)
	})
	if len(peerRows) > 60 {
		peerRows = peerRows[:60]
	}
	tf := func(b bool) string {
		if b {
			return "true"
		}
		return "false"
	}
	maxZero := func(v any) string {
		x := n(v)
		if x < 0 {
			x = 0
		}
		return strconv.FormatInt(x, 10)
	}
	return map[string]any{
		"engine": EngineName,
		"status": map[string]any{
			"gid": gid, "status": row.Status, "dir": savePath,
			"totalLength": s(row.Total), "completedLength": s(row.Completed),
			"uploadLength": s(row.Uploaded), "downloadSpeed": s(row.DownloadSpeed),
			"uploadSpeed": s(row.UploadSpeed), "connections": s(row.Connections),
			"numSeeders": s(row.NumSeeders), "infoHash": h,
			"numPieces": s(numPieces), "pieceLength": s(pieceSize),
			"errorCode": optStr(row.ErrorCode), "errorMessage": optStr(row.ErrorMessage),
			"bittorrent": map[string]any{"info": map[string]any{"name": row.Name}, "comment": get(props, "comment", "")},
			"qbState":    row.QBit.State, "ratio": t["ratio"],
		},
		"files": fileRows,
		"uris":  uris,
		"options": map[string]any{
			"max-download-limit": maxZero(t["dl_limit"]), "max-upload-limit": maxZero(t["up_limit"]),
			"download-only": tf(row.QBit.DownloadOnly),
			Sequential:      tf(row.QBit.Sequential), FirstLast: tf(row.QBit.FirstLastPiece),
		},
		"servers":  []any{},
		"peers":    peerRows,
		"pieceMap": Bucketize(pieces, 256),
	}, nil
}

// Pause one torrent (a held one is just let go of).
func (e *Engine) Pause(ctx context.Context, gid string) error {
	if g := e.halted(); g != nil && g.Release(gid) {
		return nil
	}
	return e.Client.Stop(ctx, []string{HashOf(gid)})
}

// Resume one torrent (with the session, when it is paused).
func (e *Engine) Resume(ctx context.Context, gid string) error {
	if g := e.halted(); g != nil {
		g.Hold(gid)
		return nil
	}
	return e.Client.Resume(ctx, []string{HashOf(gid)})
}

// Remove a torrent.
func (e *Engine) Remove(ctx context.Context, gid string, deleteFiles bool) error {
	return e.Client.Delete(ctx, []string{HashOf(gid)}, deleteFiles)
}

// RemoveFinished takes finished and failed torrents off the list, files kept.
func (e *Engine) RemoveFinished(ctx context.Context) (int, error) {
	if !e.Ready() {
		return 0, nil
	}
	ts, err := e.Client.Torrents(ctx, nil)
	if err != nil {
		return 0, err
	}
	var done []string
	for _, raw := range ts {
		t := pyx.M(raw)
		if s := StatusOf(pyx.StrOr(t["state"], "")); s == "complete" || s == "error" {
			done = append(done, strings.ToLower(pyx.StrOr(t["hash"], "")))
		}
	}
	if len(done) > 0 {
		if err := e.Client.Delete(ctx, done, false); err != nil {
			return 0, err
		}
	}
	return len(done), nil
}

// PauseAll torrents.
func (e *Engine) PauseAll(ctx context.Context) error {
	if g := e.halted(); g != nil {
		for _, gid := range g.Held() {
			if IsGID(gid) {
				g.Release(gid)
			}
		}
	}
	if e.Ready() {
		return e.Client.Stop(ctx, nil)
	}
	return nil
}

// ResumeAll torrents (with the session, when it is paused).
func (e *Engine) ResumeAll(ctx context.Context) error {
	if !e.Ready() {
		return nil
	}
	if g := e.halted(); g != nil {
		ts, err := e.Client.Torrents(ctx, nil)
		if err != nil {
			return err
		}
		for _, raw := range ts {
			t := pyx.M(raw)
			if StatusOf(pyx.StrOr(t["state"], "")) == "paused" {
				g.Hold(GIDFor(pyx.StrOr(t["hash"], "")))
			}
		}
		return nil
	}
	return e.Client.Resume(ctx, nil)
}

// ResumeTorrents and StopTorrents serve the session pause.
func (e *Engine) ResumeTorrents(ctx context.Context, hashes []string) error {
	return e.Client.Resume(ctx, hashes)
}

// StopTorrents serves the session pause.
func (e *Engine) StopTorrents(ctx context.Context, hashes []string) error {
	return e.Client.Stop(ctx, hashes)
}

// Retry rechecks a failed torrent or reannounces a stuck one.
func (e *Engine) Retry(ctx context.Context, gid string) (string, error) {
	h := HashOf(gid)
	t, err := e.info(ctx, h)
	if err != nil {
		return "", err
	}
	var detail string
	if Failed[pyx.StrOr(t["state"], "")] {
		err, detail = e.Client.Simple(ctx, "recheck", []string{h}), "rechecking its files"
	} else {
		err, detail = e.Client.Simple(ctx, "reannounce", []string{h}), "asking its trackers for peers again"
	}
	if err != nil {
		return "", err
	}
	if g := e.halted(); g != nil {
		g.Hold(gid)
		return detail + " once the session resumes", nil
	}
	return detail, e.Client.Resume(ctx, []string{h})
}

// SetOptions applies per-torrent options; returns what was applied.
func (e *Engine) SetOptions(ctx context.Context, gid string, options map[string]any) (map[string]any, error) {
	h := HashOf(gid)
	t, err := e.info(ctx, h)
	if err != nil {
		return nil, err
	}
	hs := []string{h}
	applied := map[string]any{}
	if v, ok := options["max-download-limit"]; ok {
		if err := e.Client.DownloadLimit(ctx, hs, ParseSpeed(v)); err != nil {
			return nil, err
		}
		applied["max-download-limit"] = v
	}
	if wanted, ok := options["download-only"]; ok && wanted != nil {
		if limits.Truthy(wanted) {
			if err := e.Client.ShareLimits(ctx, hs, 0, 0, 0); err != nil {
				return nil, err
			}
			if err := e.Client.UploadLimit(ctx, hs, UploadFloor); err != nil {
				return nil, err
			}
		} else {
			ratio := e.seedRatio()
			if ratio <= 0 {
				ratio = -1
			}
			if err := e.Client.ShareLimits(ctx, hs, ratio, -1, -1); err != nil {
				return nil, err
			}
			if err := e.Client.UploadLimit(ctx, hs, ParseSpeed(get(options, "max-upload-limit", 0))); err != nil {
				return nil, err
			}
			e.mu.Lock()
			delete(e.stopping, h)
			e.mu.Unlock()
		}
		applied["download-only"] = pyx.Str(wanted)
	} else if v, ok := options["max-upload-limit"]; ok {
		if err := e.Client.UploadLimit(ctx, hs, ParseSpeed(v)); err != nil {
			return nil, err
		}
		applied["max-upload-limit"] = v
	}
	for _, tg := range [][3]string{{Sequential, "seq_dl", "toggleSequentialDownload"},
		{FirstLast, "f_l_piece_prio", "toggleFirstLastPiecePrio"}} {
		if v, ok := options[tg[0]]; ok && limits.Truthy(v) != pyx.Truthy(t[tg[1]]) {
			if err := e.Client.Simple(ctx, tg[2], hs); err != nil {
				return nil, err
			}
			applied[tg[0]] = v
		}
	}
	if pyx.Truthy(options["dir"]) {
		if err := e.Client.SetLocation(ctx, hs, pyx.Str(options["dir"])); err != nil {
			return nil, err
		}
		applied["dir"] = options["dir"]
	}
	return applied, nil
}

// SetLevels: file index (1-based) -> 0 skip .. 3 maximum.
func (e *Engine) SetLevels(ctx context.Context, gid string, levels map[string]int64) (map[string]any, error) {
	h := HashOf(gid)
	groups := map[int64][]int64{}
	var prios []int64
	keys := make([]string, 0, len(levels))
	for k := range levels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		level := levels[k]
		if _, ok := LevelToQB[level]; !ok {
			return nil, &ValueError{fmt.Sprintf("priority must be 0-3, got %d", level)}
		}
		idx, err := strconv.ParseInt(strings.TrimSpace(k), 10, 64)
		if err != nil {
			return nil, &ValueError{fmt.Sprintf("invalid literal for int() with base 10: '%s'", k)}
		}
		p := ToQBPriority(level)
		if _, ok := groups[p]; !ok {
			prios = append(prios, p)
		}
		groups[p] = append(groups[p], idx-1)
	}
	t, err := e.info(ctx, h)
	if err != nil {
		return nil, err
	}
	st := pyx.StrOr(t["state"], "")
	for _, p := range prios {
		ids := append([]int64{}, groups[p]...)
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		if err := e.Client.FilePriority(ctx, h, ids, p); err != nil {
			return nil, err
		}
	}
	// A finished torrent given files it does not have yet starts again.
	if StoppedUP[st] {
		files, err := e.Client.Files(ctx, h)
		if err != nil {
			return nil, err
		}
		missing := false
		for _, p := range prios {
			if p <= 0 {
				continue
			}
			for _, i := range groups[p] {
				if i >= 0 && int(i) < len(files) && pyx.FloatOr(pyx.M(files[i])["progress"], 0) < 1 {
					missing = true
				}
			}
		}
		if missing {
			e.mu.Lock()
			delete(e.stopping, h)
			e.mu.Unlock()
			if err := e.Client.Resume(ctx, []string{h}); err != nil {
				return nil, err
			}
			e.onEvent("info", "Downloading the newly chosen files", map[string]any{"gid": gid})
		}
	}
	out := map[string]any{}
	for p, ids := range groups {
		for _, i := range ids {
			out[strconv.FormatInt(i+1, 10)] = FromQBPriority(p)
		}
	}
	return out, nil
}

// ValueError is a bad argument (400 at the API).
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }

// Select picks exactly these 1-based files.
func (e *Engine) Select(ctx context.Context, gid string, indices []int64) error {
	files, err := e.Client.Files(ctx, HashOf(gid))
	if err != nil {
		return err
	}
	chosen := map[int64]bool{}
	for _, i := range indices {
		chosen[i] = true
	}
	levels := map[string]int64{}
	for i := range files {
		lvl := int64(0)
		if chosen[int64(i+1)] {
			lvl = 1
		}
		levels[strconv.Itoa(i+1)] = lvl
	}
	_, err = e.SetLevels(ctx, gid, levels)
	return err
}

// Move is aria2's changePosition, on qBittorrent's queue.
func (e *Engine) Move(ctx context.Context, gid string, pos int64, how string) (int64, error) {
	h := HashOf(gid)
	hs := []string{h}
	switch {
	case how == "POS_END":
		if err := e.Client.Simple(ctx, "bottomPrio", hs); err != nil {
			return 0, err
		}
	case how == "POS_SET" && pos <= 0:
		if err := e.Client.Simple(ctx, "topPrio", hs); err != nil {
			return 0, err
		}
	default:
		t, err := e.info(ctx, h)
		if err != nil {
			return 0, err
		}
		current := n(t["priority"])
		steps := pos
		if how != "POS_CUR" {
			steps = (pos + 1) - current
		}
		ep := "increasePrio"
		if steps > 0 {
			ep = "decreasePrio"
		}
		if steps < 0 {
			steps = -steps
		}
		for i := int64(0); i < steps; i++ {
			if err := e.Client.Simple(ctx, ep, hs); err != nil {
				return 0, err
			}
		}
	}
	t, err := e.info(ctx, h)
	if err != nil {
		return 0, err
	}
	p := pyx.IntOr(t["priority"], 0)
	if !pyx.Truthy(t["priority"]) {
		p = 1
	}
	if p-1 < 0 {
		return 0, nil
	}
	return p - 1, nil
}
