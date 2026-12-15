// Package vpn is a VPN for downloads only: wireproxy runs WireGuard in user
// space with a local HTTP proxy, and a download that should use it gets
// aria2's per-download all-proxy pointing there. Nothing else changes.
package vpn

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// The pseudo-option a front-end sends with a download: auto, on or off.
const (
	ChoiceKey     = "vpn"
	DefaultFolder = "~/.config/aria-download-manager/wireguard"
)

// Choices for ChoiceKey.
var Choices = []string{"auto", "on", "off"}

// EventFunc reports to the event log.
type EventFunc func(level, msg string, extra map[string]any)

// SiteOf: a bare host, scheme/path/port/"*."/"www." taken off.
func SiteOf(entry string) string {
	text := strings.ToLower(strings.TrimSpace(entry))
	if strings.Contains(text, "://") {
		text = hostname(text)
	}
	text = strings.SplitN(text, "/", 2)[0]
	text = strings.SplitN(text, ":", 2)[0]
	for _, p := range []string{"*.", "www."} {
		text = strings.TrimPrefix(text, p)
	}
	return strings.Trim(text, ".")
}

func hostname(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Hostname())
}

// HostOf is the URL's lowercased host.
func HostOf(u string) string { return hostname(u) }

// OnList: the link's host is a listed site or one of its subdomains.
func OnList(u string, sites []string) bool {
	host := HostOf(u)
	if host == "" {
		return false
	}
	for _, s := range sites {
		if s != "" && (host == s || strings.HasSuffix(host, "."+s)) {
			return true
		}
	}
	return false
}

var (
	dnsRE     = regexp.MustCompile(`(?i)^dns\s*=`)
	numericRE = regexp.MustCompile(`^[0-9.]+$`)
	checkRE   = regexp.MustCompile(`(?i)^\s*checkalive(interval)?\s*=`)
)

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// WireproxyConfig: the WireGuard config with a CheckAlive ping and the HTTP proxy.
func WireproxyConfig(source string, port int64) string {
	lines := splitLines(source)
	dns, section := "", ""
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "[") {
			section = strings.ToLower(s)
		} else if section == "[interface]" && dnsRE.MatchString(s) {
			dns = strings.TrimSpace(strings.Split(strings.SplitN(s, "=", 2)[1], ",")[0])
		}
	}
	target := "1.1.1.1"
	if numericRE.MatchString(dns) {
		target = dns
	}
	var out []string
	for _, line := range lines {
		if checkRE.MatchString(line) {
			continue
		}
		out = append(out, line)
		if strings.ToLower(strings.TrimSpace(line)) == "[interface]" {
			out = append(out, "CheckAlive = "+target, "CheckAliveInterval = 10")
		}
	}
	out = append(out, "", "[http]", fmt.Sprintf("BindAddress = 127.0.0.1:%d", port), "")
	return strings.Join(out, "\n")
}

// OptionGetter is the aria2 call learn needs.
type OptionGetter interface {
	GetOption(ctx context.Context, gid string) (map[string]any, error)
}

// Vpn runs wireproxy and decides which downloads use it.
type Vpn struct {
	cfg      *config.Config
	stateDir string
	onEvent  EventFunc

	mu             sync.Mutex
	proc           *exec.Cmd
	procDone       chan struct{}
	connected      bool
	connectedSince float64
	lastError      string
	Restarts       int
	stopping       bool
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	routed         map[string]bool
	learning       map[string]bool
}

// New VPN.
func New(cfg *config.Config, stateDir string, onEvent EventFunc) *Vpn {
	if onEvent == nil {
		onEvent = func(string, string, map[string]any) {}
	}
	return &Vpn{cfg: cfg, stateDir: stateDir, onEvent: onEvent, routed: map[string]bool{}, learning: map[string]bool{}}
}

// Enabled is the master switch.
func (v *Vpn) Enabled() bool { return v.cfg.Bool("vpn.enabled", false) }

// Folder of WireGuard configs.
func (v *Vpn) Folder() string {
	f := v.cfg.Get("vpn.folder")
	s := DefaultFolder
	if pyx.Truthy(f) {
		s = pyx.Str(f)
	}
	return filepath.Clean(config.Expand(s))
}

// Servers: the .conf files, sorted case-insensitively.
func (v *Vpn) Servers() []string {
	folder := v.Folder()
	entries, err := os.ReadDir(folder)
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".conf") {
			if st, err := os.Stat(filepath.Join(folder, e.Name())); err == nil && st.Mode().IsRegular() {
				out = append(out, e.Name())
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return out
}

// Server is the chosen config, or the first.
func (v *Vpn) Server() string {
	chosen := ""
	if c := v.cfg.Get("vpn.server"); pyx.Truthy(c) {
		chosen = pyx.Str(c)
	}
	servers := v.Servers()
	for _, s := range servers {
		if s == chosen {
			return chosen
		}
	}
	if len(servers) > 0 {
		return servers[0]
	}
	return ""
}

// Sites on the list.
func (v *Vpn) Sites() []string {
	out := []string{}
	for _, x := range pyx.L(v.cfg.GetOr("vpn.sites", []any{})) {
		if s := SiteOf(pyx.Str(x)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Port of the HTTP proxy.
func (v *Vpn) Port() int64 { return v.cfg.Int("vpn.port", 25345) }

// ProxyURL for aria2's all-proxy.
func (v *Vpn) ProxyURL() string { return fmt.Sprintf("http://127.0.0.1:%d", v.Port()) }

func (v *Vpn) infoPort() int64 { return v.Port() + 1 }

// Binary is wireproxy's path, "" when missing.
func (v *Vpn) Binary() string {
	name := pyx.Str(v.cfg.GetOr("vpn.binary", "wireproxy"))
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	if st, err := os.Stat(name); err == nil && st.Mode().IsRegular() {
		return name
	}
	return ""
}

// Status for the snapshot.
func (v *Vpn) Status() map[string]any {
	v.mu.Lock()
	running := v.proc != nil && v.procDone != nil && !closed(v.procDone)
	connected, since, lastErr := v.connected, v.connectedSince, v.lastError
	routed := []string{}
	for g, on := range v.routed {
		if on {
			routed = append(routed, g)
		}
	}
	v.mu.Unlock()
	sort.Strings(routed)
	var sinceV any
	if since != 0 {
		sinceV = since
	}
	return map[string]any{
		"enabled": v.Enabled(), "installed": v.Binary() != "", "running": running,
		"connected": connected, "connectedSince": sinceV, "server": v.Server(),
		"servers": v.Servers(), "folder": v.Folder(), "sites": v.Sites(), "proxy": v.ProxyURL(),
		"lastError": lastErr, "routed": routed,
	}
}

func closed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// Save settings; nil leaves one alone.
func (v *Vpn) Save(enabled any, folder, server *string, sites []string, hasSites bool) error {
	values := map[string]any{}
	if enabled != nil {
		values["enabled"] = pyx.Truthy(enabled)
	}
	if folder != nil {
		f := strings.TrimSpace(*folder)
		if f == "" {
			f = DefaultFolder
		}
		values["folder"] = f
	}
	if server != nil {
		values["server"] = filepath.Base(*server)
		if *server == "" || strings.HasSuffix(*server, "/") {
			values["server"] = ""
		}
	}
	if hasSites {
		seen := []any{}
		have := map[string]bool{}
		for _, s := range sites {
			if site := SiteOf(s); site != "" && !have[site] {
				have[site] = true
				seen = append(seen, site)
			}
		}
		values["sites"] = seen
	}
	v.cfg.SetSaved("vpn", values)
	return v.cfg.Save()
}

// Wants: does this link go through the VPN for this choice?
func (v *Vpn) Wants(u, choice string) bool {
	if !v.Enabled() {
		return false
	}
	switch strings.ToLower(choice) {
	case "on":
		return true
	case "off":
		return false
	}
	return OnList(u, v.Sites())
}

// Route: the aria2 options with the choice taken out and all-proxy added
// when the VPN carries the download.
func (v *Vpn) Route(uris []string, options map[string]any) map[string]any {
	out := pyx.CopyShallow(options)
	raw, had := out[ChoiceKey]
	delete(out, ChoiceKey)
	choice := "auto"
	if had && pyx.Truthy(raw) {
		choice = strings.ToLower(pyx.Str(raw))
	}
	if pyx.Truthy(out["all-proxy"]) && choice != "on" {
		return out
	}
	for _, u := range uris {
		if v.Wants(u, choice) {
			out["all-proxy"] = v.ProxyURL()
			break
		}
	}
	return out
}

// Carries: the download's aria2 options say it goes through the VPN.
func (v *Vpn) Carries(options map[string]any) bool {
	p := ""
	if pyx.Truthy(options["all-proxy"]) {
		p = pyx.Str(options["all-proxy"])
	}
	return strings.TrimRight(p, "/") == v.ProxyURL()
}

// Learn once per download whether it uses the VPN.
func (v *Vpn) Learn(rpc OptionGetter, gids []string) {
	for _, gid := range gids {
		v.mu.Lock()
		_, known := v.routed[gid]
		if known || v.learning[gid] || strings.HasPrefix(gid, "qb-") {
			v.mu.Unlock()
			continue
		}
		v.learning[gid] = true
		v.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		opts, err := rpc.GetOption(ctx, gid)
		cancel()
		v.mu.Lock()
		if err == nil {
			v.routed[gid] = v.Carries(opts)
		}
		delete(v.learning, gid)
		v.mu.Unlock()
	}
}

// Observe a snapshot: forget gone downloads, learn new ones.
func (v *Vpn) Observe(snapshot map[string]any, rpc OptionGetter) {
	live := map[string]bool{}
	var order []string
	for _, d := range state.Rows(snapshot) {
		if g := d.GID; g != "" && !live[g] {
			live[g] = true
			order = append(order, g)
		}
	}
	v.mu.Lock()
	for g := range v.routed {
		if !live[g] {
			delete(v.routed, g)
		}
	}
	var fresh []string
	for _, g := range order {
		if _, ok := v.routed[g]; !ok && !strings.HasPrefix(g, "qb-") {
			fresh = append(fresh, g)
		}
	}
	v.mu.Unlock()
	if len(fresh) > 20 {
		fresh = fresh[:20]
	}
	if len(fresh) > 0 && rpc != nil {
		go v.Learn(rpc, fresh)
	}
}

func (v *Vpn) writeConfig() (string, error) {
	source, err := os.ReadFile(filepath.Join(v.Folder(), v.Server()))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(v.stateDir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(v.stateDir, "wireproxy.conf")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	_, werr := f.WriteString(WireproxyConfig(string(source), v.Port()))
	cerr := f.Close()
	_ = os.Chmod(path, 0o600)
	if werr != nil {
		return "", werr
	}
	return path, cerr
}

func (v *Vpn) fail(msg string) {
	v.mu.Lock()
	v.lastError = msg
	v.mu.Unlock()
	v.onEvent("error", "VPN: "+msg, nil)
}

// Start wireproxy when the VPN is on.
func (v *Vpn) Start() {
	v.mu.Lock()
	v.stopping = false
	v.mu.Unlock()
	if !v.Enabled() {
		return
	}
	binary := v.Binary()
	if binary == "" {
		v.fail("wireproxy isn’t installed. Install it with: sudo pacman -S wireproxy")
		return
	}
	server := v.Server()
	if server == "" {
		v.fail("No WireGuard config (.conf) found in " + v.Folder())
		return
	}
	cfgPath, err := v.writeConfig()
	if err != nil {
		v.fail(fmt.Sprintf("Couldn’t read %s: %s", server, pyErr(err)))
		return
	}
	if err := v.spawn(binary, cfgPath); err != nil {
		v.fail(err.Error())
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.mu.Lock()
	v.cancel = cancel
	v.mu.Unlock()
	v.wg.Add(2)
	go func() { defer v.wg.Done(); v.monitor(ctx, binary, cfgPath) }()
	go func() { defer v.wg.Done(); v.watch(ctx) }()
	v.onEvent("info", "Starting the VPN with "+server, nil)
}

func pyErr(err error) string {
	if pe, ok := err.(*os.PathError); ok {
		if errno, ok := pe.Err.(syscall.Errno); ok {
			return fmt.Sprintf("[Errno %d] %s: '%s'", int(errno), pyStrerror(errno), pe.Path)
		}
	}
	return err.Error()
}

func pyStrerror(e syscall.Errno) string {
	s := e.Error()
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (v *Vpn) spawn(binary, cfgPath string) error {
	cmd := exec.Command(binary, "-s", "-c", cfgPath, "-i", fmt.Sprintf("127.0.0.1:%d", v.infoPort()))
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	v.mu.Lock()
	v.proc, v.procDone = cmd, done
	v.mu.Unlock()
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := strings.TrimSpace(strings.ToValidUTF8(sc.Text(), "�"))
			if line != "" {
				v.mu.Lock()
				v.lastError = line
				v.mu.Unlock()
				v.onEvent("warn", "VPN: "+line, map[string]any{"source": "wireproxy"})
			}
		}
		_ = cmd.Wait()
		close(done)
	}()
	return nil
}

func exitCode(cmd *exec.Cmd) int {
	if cmd.ProcessState == nil {
		return -1
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

func (v *Vpn) monitor(ctx context.Context, binary, cfgPath string) {
	backoff := time.Second
	for {
		v.mu.Lock()
		proc, done := v.proc, v.procDone
		v.mu.Unlock()
		if proc == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		v.mu.Lock()
		stopping := v.stopping
		v.mu.Unlock()
		if stopping {
			return
		}
		v.setConnected(false)
		v.onEvent("error", fmt.Sprintf("VPN: wireproxy exited with code %d", exitCode(proc)), nil)
		v.mu.Lock()
		v.Restarts++
		v.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
		_ = v.spawn(binary, cfgPath)
	}
}

func (v *Vpn) watch(ctx context.Context) {
	u := fmt.Sprintf("http://127.0.0.1:%d/readyz", v.infoPort())
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	for {
		ok := false
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		if res, err := client.Do(req); err == nil {
			ok = res.StatusCode == 200
			res.Body.Close()
		}
		if ctx.Err() != nil {
			return
		}
		v.setConnected(ok)
		wait := 2 * time.Second
		if ok {
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (v *Vpn) setConnected(ok bool) {
	v.mu.Lock()
	if ok == v.connected {
		v.mu.Unlock()
		return
	}
	v.connected = ok
	hasProc := v.proc != nil
	if ok {
		v.connectedSince = float64(time.Now().UnixNano()) / 1e9
		v.lastError = ""
	} else {
		v.connectedSince = 0
	}
	v.mu.Unlock()
	if ok {
		v.onEvent("info", "VPN connected via "+v.Server(), nil)
	} else if hasProc {
		v.onEvent("warn", "The VPN tunnel isn’t responding. Downloads that use it can’t connect until it’s back.", nil)
	}
}

// Stop wireproxy.
func (v *Vpn) Stop() {
	v.mu.Lock()
	v.stopping = true
	cancel := v.cancel
	v.cancel = nil
	proc, done := v.proc, v.procDone
	v.proc, v.procDone = nil, nil
	v.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if proc != nil && done != nil && !closed(done) {
		_ = proc.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = proc.Process.Kill()
			<-done
		}
	}
	v.wg.Wait()
	v.mu.Lock()
	v.connected = false
	v.connectedSince = 0
	v.mu.Unlock()
}

// Reload restarts with the current settings.
func (v *Vpn) Reload() {
	v.Stop()
	v.mu.Lock()
	v.lastError = ""
	v.mu.Unlock()
	v.Start()
}

// SetRouted records one download's own choice (through the VPN or not).
func (v *Vpn) SetRouted(gid string, on bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.routed == nil {
		v.routed = map[string]bool{}
	}
	v.routed[gid] = on
}
