package aria2

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/limits"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// EventFunc reports to the manager's event log.
type EventFunc func(level, message string, extra map[string]any)

// SupervisorError is a startup failure worth showing as it is.
type SupervisorError struct{ Msg string }

func (e *SupervisorError) Error() string { return e.Msg }

// Alive reports whether a pid exists.
func Alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Supervisor owns the aria2c process when aria2.managed is true. Unmanaged,
// it only probes an already-running aria2c so the rest behaves the same.
type Supervisor struct {
	cfg     *config.Config
	rpc     *Client
	onEvent EventFunc

	mu         sync.Mutex
	proc       *exec.Cmd
	procDone   chan struct{}
	procCode   int
	adopted    bool
	adoptedPID int
	version    string
	startedAt  time.Time
	restarts   int
	lastError  string
	stopping   bool
	monitorCtl context.CancelFunc
}

// NewSupervisor wires a supervisor.
func NewSupervisor(cfg *config.Config, rpc *Client, onEvent EventFunc) *Supervisor {
	return &Supervisor{cfg: cfg, rpc: rpc, onEvent: onEvent}
}

func (s *Supervisor) event(level, msg string, extra map[string]any) {
	if s.onEvent != nil {
		s.onEvent(level, msg, extra)
	}
}

// Managed is aria2.managed.
func (s *Supervisor) Managed() bool { return s.cfg.Bool("aria2.managed", true) }

// Version of the aria2c talked to.
func (s *Supervisor) Version() string { s.mu.Lock(); defer s.mu.Unlock(); return s.version }

// LastError seen from aria2c.
func (s *Supervisor) LastError() string { s.mu.Lock(); defer s.mu.Unlock(); return s.lastError }

func (s *Supervisor) procRunning() bool {
	if s.proc == nil || s.procDone == nil {
		return false
	}
	select {
	case <-s.procDone:
		return false
	default:
		return true
	}
}

// Status for the API.
func (s *Supervisor) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.procRunning()
	if s.adopted {
		running = s.adoptedPID == 0 || Alive(s.adoptedPID)
	}
	managed := s.Managed()
	var pid any
	if running && s.proc != nil && s.proc.Process != nil {
		pid = s.proc.Process.Pid
	} else if s.adoptedPID != 0 {
		pid = s.adoptedPID
	}
	uptime := any(0)
	if !s.startedAt.IsZero() {
		uptime = pyx.Round(time.Since(s.startedAt).Seconds(), 1)
	}
	runningOut := running
	if !managed {
		runningOut = s.version != ""
	}
	return map[string]any{
		"managed":      managed,
		"running":      runningOut,
		"adopted":      s.adopted,
		"pid":          pid,
		"version":      s.version,
		"rpc_url":      s.rpc.URL(),
		"uptime":       uptime,
		"restarts":     s.restarts,
		"last_error":   s.lastError,
		"log_file":     s.cfg.Get("aria2.log_file"),
		"session_file": s.cfg.Get("aria2.session_file"),
	}
}

func (s *Supervisor) binary() (string, error) {
	bin := s.cfg.Str("aria2.binary", "aria2c")
	if p, err := exec.LookPath(bin); err == nil {
		return p, nil
	}
	if st, err := os.Stat(bin); err == nil && st.Mode().IsRegular() {
		return bin, nil
	}
	return "", &SupervisorError{fmt.Sprintf("aria2c binary '%s' not found in PATH. "+
		"Install it (Arch: sudo pacman -S aria2) or set aria2.binary in config.yaml.", bin)}
}

// BuildArgv is the aria2c command line.
func (s *Supervisor) BuildArgv() ([]string, error) {
	rpc := pyx.M(s.cfg.Get("aria2.rpc"))
	session := config.Expand(s.cfg.Str("aria2.session_file", ""))
	logFile := config.Expand(s.cfg.Str("aria2.log_file", ""))
	_ = os.MkdirAll(filepath.Dir(session), 0o755)
	_ = os.MkdirAll(filepath.Dir(logFile), 0o755)
	bin, err := s.binary()
	if err != nil {
		return nil, err
	}
	host := pyx.StrOr(rpc["host"], "127.0.0.1")
	listenAll := "false"
	if host != "127.0.0.1" && host != "localhost" {
		listenAll = "true"
	}
	port := pyx.IntOr(rpc["port"], 6800)
	if _, has := rpc["port"]; !has {
		port = 6800
	}
	argv := []string{
		bin,
		"--enable-rpc=true",
		"--rpc-listen-all=" + listenAll,
		fmt.Sprintf("--rpc-listen-port=%d", port),
		"--rpc-allow-origin-all=true",
		"--rpc-max-request-size=64M",
		"--save-session=" + session,
		"--save-session-interval=30",
		"--log=" + logFile,
		"--daemon=false",
		"--quiet=false",
	}
	if pyx.Truthy(rpc["secret"]) {
		argv = append(argv, "--rpc-secret="+pyx.Str(rpc["secret"]))
	}
	if st, err := os.Stat(session); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		argv = append(argv, "--input-file="+session)
	}
	options := pyx.M(s.cfg.Get("aria2.options"))
	keys := optionOrder(options)
	set := func(key, value string) {
		if _, ok := options[key]; !ok {
			keys = append(keys, key)
		}
		options[key] = value
	}
	if pyx.Truthy(s.cfg.Get("torrent.download_only")) {
		// Download-only torrents: hold uploads at the floor from the start.
		set("max-overall-upload-limit", limits.UploadFloor)
	}
	if limits.SlowEnabled(s.cfg) {
		set("max-overall-download-limit", limits.SlowLimit(s.cfg))
	}
	for _, key := range keys {
		value := options[key]
		if l, ok := value.([]any); ok {
			for _, item := range l {
				argv = append(argv, "--"+key+"="+pyx.Str(item))
			}
		} else {
			argv = append(argv, "--"+key+"="+pyx.Str(value))
		}
	}
	if dir := options["dir"]; pyx.Truthy(dir) {
		_ = os.MkdirAll(pyx.Str(dir), 0o755)
	}
	for _, a := range pyx.L(s.cfg.Get("aria2.extra_args")) {
		argv = append(argv, pyx.Str(a))
	}
	return argv, nil
}

// optionOrder: Go maps have no order; keep the command line stable.
func optionOrder(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// FindOnPort is the pid of an aria2c listening on our RPC port, via /proc.
// requireSession demands that it references our session file too, which
// proves it is one of ours rather than someone else's aria2c.
func (s *Supervisor) FindOnPort(requireSession bool) int {
	port := s.cfg.Int("aria2.rpc.port", 6800)
	session := s.cfg.Str("aria2.session_file", "")
	needle := fmt.Sprintf("--rpc-listen-port=%d", port)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		cmd := string(raw)
		if !strings.Contains(cmd, "aria2c") || !strings.Contains(cmd, needle) {
			continue
		}
		if requireSession && session != "" && !strings.Contains(cmd, session) {
			continue
		}
		return pid
	}
	return 0
}

// inspectPort: who owns our RPC port: "free", "ours", "stale" or "foreign".
func (s *Supervisor) inspectPort(probe time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), probe)
	defer cancel()
	info, err := s.rpc.GetVersion(ctx)
	if err == nil {
		s.mu.Lock()
		s.version = pyx.StrOr(info["version"], "?")
		s.mu.Unlock()
		return "ours"
	}
	var aerr *Error
	switch {
	case errors.As(err, &aerr):
		// It replied, but not usefully. A non-JSON reply is not aria2 at all.
		if strings.Contains(aerr.Error(), "non-JSON") {
			return "foreign"
		}
		if s.FindOnPort(true) != 0 {
			return "stale"
		}
		return "foreign"
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		return "foreign"
	case isRefused(err):
		return "free"
	}
	return "foreign"
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isRefused(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// reclaim stops an aria2c of ours that outlived its manager. SIGTERM saves
// its session.
func (s *Supervisor) reclaim(pid int) bool {
	s.event("warn", fmt.Sprintf("Reclaiming RPC port from a leftover aria2c (pid %d)", pid), nil)
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 40; i++ { // up to 8s to save its session and exit
		if !Alive(pid) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	for i := 0; i < 10; i++ {
		if !Alive(pid) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func (s *Supervisor) startupTimeout() time.Duration {
	return time.Duration(s.cfg.Float("aria2.startup_timeout", 20.0) * float64(time.Second))
}

// Start adopts, reclaims or spawns aria2c and waits for its RPC.
func (s *Supervisor) Start() error {
	s.mu.Lock()
	s.stopping = false
	s.mu.Unlock()
	if !s.Managed() {
		if err := s.waitReady(s.startupTimeout()); err != nil {
			return err
		}
		s.mu.Lock()
		s.startedAt = time.Now()
		v := s.version
		s.mu.Unlock()
		s.event("info", "Attached to external aria2c "+v, nil)
		return nil
	}
	port := pyx.Str(s.cfg.Get("aria2.rpc.port"))
	switch s.inspectPort(5 * time.Second) {
	case "ours":
		// An aria2c from a previous run still talks to us: adopt it,
		// downloads and all, rather than fighting for the port.
		pid := s.FindOnPort(false)
		s.mu.Lock()
		s.adopted = true
		s.adoptedPID = pid
		s.startedAt = time.Now()
		v := s.version
		s.mu.Unlock()
		msg := fmt.Sprintf("Adopted the aria2c already running on port %s (version %s", port, v)
		if pid != 0 {
			msg += fmt.Sprintf(", pid %d", pid)
		}
		s.event("info", msg+")", nil)
		s.startMonitor(s.monitorAdopted)
		return nil
	case "stale":
		if pid := s.FindOnPort(true); pid != 0 && !s.reclaim(pid) {
			return &SupervisorError{fmt.Sprintf("An old aria2c (pid %d) is holding RPC port %s and would not stop. "+
				"Kill it manually, or set a different aria2.rpc.port.", pid, port)}
		}
	case "foreign":
		return &SupervisorError{fmt.Sprintf("Something else is already listening on RPC port %s and it is not an aria2c of ours. "+
			"Stop it, or set a different aria2.rpc.port in config.yaml.", port)}
	}
	argv, err := s.BuildArgv()
	if err != nil {
		return err
	}
	head := argv
	if len(head) > 6 {
		head = head[:6]
	}
	s.event("info", "Starting aria2c…", map[string]any{"detail": strings.Join(head, " ") + " …"})
	if err := s.spawn(argv); err != nil {
		return err
	}
	if err := s.waitReady(s.startupTimeout()); err != nil {
		s.terminate()
		return err
	}
	s.mu.Lock()
	s.startedAt = time.Now()
	s.lastError = ""
	pid := s.proc.Process.Pid
	v := s.version
	s.mu.Unlock()
	s.event("info", fmt.Sprintf("aria2c %s ready (pid %d)", v, pid), nil)
	s.startMonitor(s.monitor)
	return nil
}

func (s *Supervisor) startMonitor(run func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.monitorCtl = cancel
	s.mu.Unlock()
	go run(ctx)
}

func (s *Supervisor) spawn(argv []string) error {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	s.mu.Lock()
	s.proc = cmd
	s.procDone = done
	s.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		s.drainOutput(bufio.NewReader(out))
		close(drained)
	}()
	go func() {
		<-drained
		err := cmd.Wait()
		code := 0
		if err != nil {
			code = -1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					code = -int(ws.Signal())
				} else {
					code = ee.ExitCode()
				}
			}
		}
		s.mu.Lock()
		s.procCode = code
		s.mu.Unlock()
		close(done)
	}()
	return nil
}

// drainOutput surfaces aria2c's own stdout/stderr as manager events.
func (s *Supervisor) drainOutput(r *bufio.Reader) {
	for {
		raw, err := r.ReadString('\n')
		line := strings.TrimRight(strings.ToValidUTF8(raw, "�"), " \t\r\n")
		if line != "" {
			low := strings.ToLower(line)
			if strings.Contains(low, "error") || strings.Contains(low, "exception") {
				s.mu.Lock()
				s.lastError = line
				s.mu.Unlock()
				s.event("error", line, map[string]any{"source": "aria2c"})
			} else if strings.Contains(low, "warn") {
				s.event("warn", line, map[string]any{"source": "aria2c"})
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *Supervisor) waitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		s.mu.Lock()
		exited := false
		code := 0
		if s.Managed() && s.proc != nil && s.procDone != nil {
			select {
			case <-s.procDone:
				exited, code = true, s.procCode
			default:
			}
		}
		s.mu.Unlock()
		if exited {
			return &SupervisorError{fmt.Sprintf("aria2c exited during startup (code %d). Check %s",
				code, s.cfg.Str("aria2.log_file", ""))}
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.rpc.Timeout)
		info, err := s.rpc.GetVersion(ctx)
		cancel()
		if err == nil {
			s.mu.Lock()
			s.version = pyx.StrOr(info["version"], "?")
			s.mu.Unlock()
			return nil
		}
		last = err
		time.Sleep(250 * time.Millisecond)
	}
	return &SupervisorError{fmt.Sprintf("aria2 RPC at %s not reachable: %v", s.rpc.URL(), last)}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Supervisor) isStopping() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.stopping }

// monitorAdopted watches an adopted aria2c; if it goes away, start our own.
func (s *Supervisor) monitorAdopted(ctx context.Context) {
	for !s.isStopping() {
		if !sleepCtx(ctx, 5*time.Second) || s.isStopping() {
			return
		}
		c, cancel := context.WithTimeout(ctx, s.rpc.Timeout)
		_, err := s.rpc.GetVersion(c)
		cancel()
		if err == nil {
			continue
		}
		if s.isStopping() || ctx.Err() != nil {
			return
		}
		s.event("error", "The adopted aria2c disappeared; starting our own", nil)
		s.mu.Lock()
		s.adopted = false
		s.adoptedPID = 0
		s.mu.Unlock()
		if err := s.Start(); err != nil {
			s.mu.Lock()
			s.lastError = err.Error()
			s.mu.Unlock()
			s.event("error", "Could not start aria2c: "+err.Error(), nil)
		}
		return
	}
}

// monitor restarts aria2c if it dies unexpectedly.
func (s *Supervisor) monitor(ctx context.Context) {
	backoff := 1.0
	for !s.isStopping() {
		s.mu.Lock()
		done := s.procDone
		s.mu.Unlock()
		if done == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		if s.isStopping() {
			return
		}
		s.mu.Lock()
		s.lastError = fmt.Sprintf("aria2c exited with code %d", s.procCode)
		msg := s.lastError
		s.mu.Unlock()
		s.event("error", msg, nil)
		if !s.cfg.Bool("aria2.restart_on_exit", true) {
			return
		}
		s.mu.Lock()
		s.restarts++
		s.mu.Unlock()
		if !sleepCtx(ctx, time.Duration(backoff*float64(time.Second))) {
			return
		}
		backoff = math.Min(backoff*2, 30)
		err := func() error {
			argv, err := s.BuildArgv()
			if err != nil {
				return err
			}
			if err := s.spawn(argv); err != nil {
				return err
			}
			return s.waitReady(s.startupTimeout())
		}()
		if err != nil {
			s.event("error", "aria2c restart failed: "+err.Error(), nil)
			continue
		}
		s.mu.Lock()
		s.startedAt = time.Now()
		pid := s.proc.Process.Pid
		s.mu.Unlock()
		backoff = 1
		s.event("info", fmt.Sprintf("aria2c restarted (pid %d)", pid), nil)
	}
}

func (s *Supervisor) terminate() {
	s.mu.Lock()
	proc, done := s.proc, s.procDone
	s.mu.Unlock()
	if proc == nil || done == nil {
		return
	}
	select {
	case <-done:
		return
	default:
	}
	_ = proc.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		_ = proc.Process.Kill()
		<-done
	}
}

func (s *Supervisor) quietCall(f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.rpc.Timeout)
	defer cancel()
	return f(ctx)
}

// Stop saves the session and stops aria2c (unless aria2.stop_on_exit is off).
func (s *Supervisor) Stop() {
	s.mu.Lock()
	s.stopping = true
	if s.monitorCtl != nil {
		s.monitorCtl()
		s.monitorCtl = nil
	}
	s.mu.Unlock()
	if !s.Managed() {
		return
	}
	save := func(ctx context.Context) error { _, err := s.rpc.SaveSession(ctx); return err }
	shutdown := func(ctx context.Context) error { _, err := s.rpc.Shutdown(ctx, false); return err }
	if !s.cfg.Bool("aria2.stop_on_exit", true) {
		// Leave it downloading; the next run adopts it via the stored secret.
		s.event("info", "Leaving aria2c running (aria2.stop_on_exit is false)", nil)
		_ = s.quietCall(save)
		return
	}
	s.mu.Lock()
	adopted, apid := s.adopted, s.adoptedPID
	s.mu.Unlock()
	if adopted {
		_ = s.quietCall(save)
		_ = s.quietCall(shutdown)
		if apid != 0 {
			for i := 0; i < 40 && Alive(apid); i++ {
				time.Sleep(200 * time.Millisecond)
			}
		}
		s.mu.Lock()
		s.adopted, s.adoptedPID = false, 0
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	running := s.procRunning()
	done := s.procDone
	s.mu.Unlock()
	if running {
		err := s.quietCall(save)
		if err == nil {
			err = s.quietCall(shutdown)
		}
		if err == nil {
			select {
			case <-done:
			case <-time.After(8 * time.Second):
				err = errors.New("timeout")
			}
		}
		if err != nil {
			s.terminate()
		}
	}
	s.mu.Lock()
	s.proc, s.procDone = nil, nil
	s.mu.Unlock()
}

// Restart stops and starts again.
func (s *Supervisor) Restart() error {
	s.Stop()
	s.mu.Lock()
	s.restarts++
	s.mu.Unlock()
	return s.Start()
}

// SetLastError records why aria2c is unavailable, for the status.
func (s *Supervisor) SetLastError(msg string) { s.mu.Lock(); s.lastError = msg; s.mu.Unlock() }
