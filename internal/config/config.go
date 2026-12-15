// Package config loads, merges and saves config.yaml.
//
// Only the keys that differ from Defaults are written back, so the file stays
// readable and later default changes still reach the user.
package config

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// StateDir is where the manager keeps its own files.
func StateDir() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(home(), ".local", "share")
	}
	return filepath.Join(base, "aria-download-manager")
}

func home() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "/"
}

// ProjectDir is the checkout: the nearest folder above the executable that
// holds config.example.yaml (ARIA_PROJECT_DIR overrides it), else the
// working directory.
func ProjectDir() string {
	if dir := os.Getenv("ARIA_PROJECT_DIR"); dir != "" {
		return dir
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		for dir := filepath.Dir(exe); ; dir = filepath.Dir(dir) {
			if _, err := os.Stat(filepath.Join(dir, "config.example.yaml")); err == nil {
				return dir
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	wd, _ := os.Getwd()
	return wd
}

// Defaults: every key under aria2.options must be a real aria2c long option,
// passed straight to the process as --key=value (aria2c aborts on unknown ones).
func Defaults() map[string]any {
	state := StateDir()
	return map[string]any{
		"server": map[string]any{
			// Blank = $XDG_RUNTIME_DIR/aria-download-manager.sock.
			"socket": "",
		},
		"poll_interval":      1.0,
		"poll_interval_idle": 2.0,
		"aria2": map[string]any{
			"managed":         true,
			"binary":          "aria2c",
			"restart_on_exit": true,
			"stop_on_exit":    true,
			"startup_timeout": 20.0,
			"rpc": map[string]any{
				"host":   "127.0.0.1",
				"port":   6800,
				"secret": "",
			},
			"session_file": filepath.Join(state, "aria2.session"),
			"log_file":     filepath.Join(state, "aria2.log"),
			"extra_args":   []any{},
			"options": map[string]any{
				"dir":                        filepath.Join(home(), "Downloads"),
				"continue":                   "false",
				"max-concurrent-downloads":   "5",
				"max-connection-per-server":  "16",
				"split":                      "16",
				"min-split-size":             "1M",
				"max-tries":                  "10",
				"retry-wait":                 "5",
				"timeout":                    "60",
				"connect-timeout":            "30",
				"max-overall-download-limit": "0",
				"max-download-limit":         "0",
				"max-overall-upload-limit":   "0",
				"max-upload-limit":           "0",
				"file-allocation":            "prealloc",
				"auto-file-renaming":         "true",
				"allow-overwrite":            "false",
				"disk-cache":                 "32M",
				"follow-torrent":             "true",
				"bt-max-peers":               "55",
				"seed-ratio":                 "1.0",
				"enable-dht":                 "true",
				"http-accept-gzip":           "true",
				"remote-time":                "true",
				"console-log-level":          "warn",
				"log-level":                  "notice",
				"summary-interval":           "0",
			},
		},
		"history": map[string]any{
			"enabled":     true,
			"file":        filepath.Join(state, "history.json"),
			"max_entries": 2000,
		},
		"slow_mode": map[string]any{
			"enabled":        false,
			"download_limit": "1M",
		},
		"torrent": map[string]any{
			"download_only":        false,
			"engine":               "auto",
			"max_active_downloads": 3,
			"max_active_seeding":   3,
			"max_active":           5,
		},
		"remote": map[string]any{
			"enabled":     true,
			"folder":      "",
			"auto_copy":   true,
			"copy_dir":    "",
			"connections": 8,
		},
		"desktop": map[string]any{
			"float_windows": true,
		},
		"qbittorrent": map[string]any{
			"managed":         true,
			"binary":          "qbittorrent-nox",
			"host":            "127.0.0.1",
			"port":            8089,
			"username":        "",
			"password":        "",
			"profile":         filepath.Join(state, "qbittorrent"),
			"restart_on_exit": true,
			"stop_on_exit":    true,
			"startup_timeout": 30.0,
		},
		"finish": map[string]any{
			"countdown_seconds": 60,
			"shutdown_command":  []any{"systemctl", "poweroff"},
			"suspend_command":   []any{"systemctl", "suspend"},
		},
		"vpn": map[string]any{
			"enabled": false,
			"folder":  "~/.config/aria-download-manager/wireguard",
			"server":  "",
			"sites":   []any{},
			"port":    25345,
			"binary":  "wireproxy",
		},
		"routing": map[string]any{
			"enabled":    false,
			"folders":    map[string]any{},
			"extensions": map[string]any{},
		},
		"rules_enabled":      true,
		"rules_speed_source": "hybrid",
		"rules": []any{
			map[string]any{
				"name":        "stall-recovery",
				"enabled":     true,
				"description": "Pause+resume a download that drops below 50 KiB/s for 3s.",
				"when": map[string]any{
					"statuses":        []any{"active"},
					"speed_below":     51200,
					"for_seconds":     3,
					"min_age_seconds": 8,
					"max_progress":    99.0,
				},
				"action":               "pause_resume",
				"resume_after_seconds": 1.5,
				"cooldown_seconds":     25,
				"max_triggers":         20,
			},
			map[string]any{
				"name":        "dead-download-restart",
				"enabled":     false,
				"description": "Fully re-add a download stuck at 0 B/s for 60s.",
				"when": map[string]any{
					"statuses":        []any{"active"},
					"speed_below":     1,
					"for_seconds":     60,
					"min_age_seconds": 15,
				},
				"action":           "restart",
				"cooldown_seconds": 120,
				"max_triggers":     5,
			},
		},
	}
}

// Expand is os.path.expandvars then expanduser.
func Expand(path string) string {
	path = os.Expand(path, func(name string) string {
		if v, ok := os.LookupEnv(name); ok {
			return v
		}
		return "$" + name
	})
	if path == "~" {
		return home()
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home(), path[2:])
	}
	return path
}

// TorrentQueueKeys: the settings UIs' keys for qBittorrent's queue limits ->
// their name under "torrent:". Never aria2 options.
var TorrentQueueKeys = map[string]string{
	"torrent-max-active-downloads": "max_active_downloads",
	"torrent-max-active-seeding":   "max_active_seeding",
	"torrent-max-active":           "max_active",
}

// Config is the mutable config backed by a YAML file. Data is guarded by mu:
// read it through Get, change it through Update.
type Config struct {
	Path          string
	mu            sync.RWMutex
	saveMu        sync.Mutex
	user          map[string]any
	data          map[string]any
	RuntimeSecret string
}

// New loads the config at path ("" = the checkout's config.yaml).
func New(path string) (*Config, error) {
	if path == "" {
		path = filepath.Join(ProjectDir(), "config.yaml")
	}
	c := &Config{Path: Expand(path)}
	if err := c.Load(); err != nil {
		return nil, err
	}
	return c, nil
}

// Load (re)reads the file.
func (c *Config) Load() error {
	user := map[string]any{}
	if raw, err := os.ReadFile(c.Path); err == nil {
		var loaded any
		if err := yaml.Unmarshal(raw, &loaded); err != nil {
			return fmt.Errorf("%s: %w", c.Path, err)
		}
		if loaded != nil {
			m, ok := fromYAML(loaded).(map[string]any)
			if !ok {
				return fmt.Errorf("%s: top level must be a mapping", c.Path)
			}
			user = m
		}
	}
	c.mu.Lock()
	c.user = user
	c.data = pyx.DeepMerge(Defaults(), user)
	c.mu.Unlock()
	c.postLoad()
	return nil
}

// fromYAML makes yaml.v3's decoded values JSON-shaped (map[string]any,
// []any, float64 for floats, int for ints).
func fromYAML(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			x[k] = fromYAML(item)
		}
		return x
	case map[any]any:
		out := map[string]any{}
		for k, item := range x {
			out[pyx.Str(k)] = fromYAML(item)
		}
		return out
	case []any:
		for i, item := range x {
			x[i] = fromYAML(item)
		}
		return x
	case int64:
		return int(x)
	case uint64:
		return int(x)
	}
	return v
}

func (c *Config) postLoad() {
	c.mu.Lock()
	aria2 := c.data["aria2"].(map[string]any)
	rpc := pyx.M(aria2["rpc"])
	aria2["rpc"] = rpc
	secret := pyx.StrOr(rpc["secret"], "")
	if !pyx.Truthy(rpc["secret"]) {
		secret = ""
	}
	managed, has := aria2["managed"]
	if secret == "" && (!has || pyx.Truthy(managed)) {
		// Kept in the state dir rather than in memory so that a new run can
		// still talk to an aria2c left behind by an old one and adopt it.
		secret = c.storedSecret()
	}
	rpc["secret"] = secret
	for _, key := range []string{"session_file", "log_file"} {
		aria2[key] = Expand(pyx.Str(aria2[key]))
	}
	qbt := pyx.M(c.data["qbittorrent"])
	c.data["qbittorrent"] = qbt
	if pyx.Truthy(qbt["profile"]) {
		qbt["profile"] = Expand(pyx.Str(qbt["profile"]))
	}
	history := pyx.M(c.data["history"])
	c.data["history"] = history
	if pyx.Truthy(history["file"]) {
		history["file"] = Expand(pyx.Str(history["file"]))
	}
	options := pyx.M(aria2["options"])
	aria2["options"] = options
	// "download-only" is the manager's own setting, never an aria2c flag:
	// move it where it belongs and clean the file.
	stray := false
	delete(options, "download-only")
	needSave := false
	userOptions := userAria2Options(c.user)
	if v, ok := userOptions["download-only"]; ok {
		delete(userOptions, "download-only")
		switch strings.ToLower(strings.TrimSpace(pyx.Str(v))) {
		case "true", "1", "yes", "on":
			stray = true
		}
		torrent, ok := c.data["torrent"].(map[string]any)
		if !ok {
			torrent = map[string]any{}
			c.data["torrent"] = torrent
		}
		torrent["download_only"] = stray || pyx.Truthy(torrent["download_only"])
		ut, ok := c.user["torrent"].(map[string]any)
		if !ok {
			ut = map[string]any{}
			c.user["torrent"] = ut
		}
		ut["download_only"] = torrent["download_only"]
		needSave = true
	}
	if c.moveQueueLimits(options) {
		needSave = true
	}
	if c.settleContinue(options) {
		needSave = true
	}
	if pyx.Truthy(options["dir"]) {
		options["dir"] = Expand(pyx.Str(options["dir"]))
	}
	clean := map[string]any{}
	for k, v := range options {
		if v != nil {
			clean[k] = pyx.Stringify(v)
		}
	}
	aria2["options"] = clean
	c.mu.Unlock()
	if needSave {
		_ = c.Save() // a read-only config is not fatal
	}
}

func userAria2Options(user map[string]any) map[string]any {
	aria2, ok := user["aria2"].(map[string]any)
	if !ok {
		return map[string]any{}
	}
	opts, ok := aria2["options"].(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return opts
}

// moveQueueLimits: qBittorrent's queue limits saved among the aria2 options
// would stop aria2c from starting; move them under "torrent:".
func (c *Config) moveQueueLimits(options map[string]any) bool {
	userOptions := userAria2Options(c.user)
	moved := map[string]any{}
	for key, name := range TorrentQueueKeys {
		delete(options, key)
		if v, ok := userOptions[key]; ok {
			moved[name] = v
			delete(userOptions, key)
		}
	}
	if len(moved) == 0 {
		return false
	}
	for _, holder := range []map[string]any{c.data, c.user} {
		t, ok := holder["torrent"].(map[string]any)
		if !ok {
			t = map[string]any{}
			holder["torrent"] = t
		}
		for name, v := range moved {
			if n, err := strconv.Atoi(strings.TrimSpace(pyx.Str(v))); err == nil {
				if n < 0 {
					n = 0
				}
				t[name] = n
			}
		}
	}
	return true
}

// settleContinue: once, turn off `continue`, which config.example.yaml used to
// set (it wrote a different file of the same name over an existing one).
func (c *Config) settleContinue(options map[string]any) bool {
	var done []any
	if l, ok := c.user["migrated"].([]any); ok {
		done = l
	}
	for _, d := range done {
		if d == "continue-off" {
			return false
		}
	}
	userOptions := userAria2Options(c.user)
	if _, ok := userOptions["continue"]; ok {
		delete(userOptions, "continue")
		options["continue"] = "false"
	}
	migrated := append(append([]any{}, done...), "continue-off")
	c.user["migrated"] = migrated
	c.data["migrated"] = pyx.DeepCopy(migrated)
	_, err := os.Stat(c.Path)
	return err == nil // nothing written yet: the next save records it
}

func (c *Config) storedSecret() string {
	if c.RuntimeSecret != "" {
		return c.RuntimeSecret
	}
	path := filepath.Join(StateDir(), "rpc-secret")
	if raw, err := os.ReadFile(path); err == nil {
		if s := strings.TrimSpace(string(raw)); s != "" {
			c.RuntimeSecret = s
			return s
		}
	}
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	c.RuntimeSecret = base64.RawURLEncoding.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
		if os.WriteFile(path, []byte(c.RuntimeSecret), 0o600) == nil {
			_ = os.Chmod(path, 0o600)
		}
	}
	return c.RuntimeSecret
}

// Save persists the user-visible subset of the current config.
func (c *Config) Save() error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	payload := pyx.CopyMap(c.user)
	rules := c.data["rules"]
	if rules == nil {
		rules = []any{}
	}
	payload["rules"] = pyx.DeepCopy(rules)
	enabled, has := c.data["rules_enabled"]
	payload["rules_enabled"] = !has || pyx.Truthy(enabled)
	c.mu.Unlock()
	raw, err := marshalYAML(payload)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o755); err != nil {
		return err
	}
	tmp := c.Path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, c.Path); err != nil {
		return err
	}
	c.mu.Lock()
	c.user = payload
	c.mu.Unlock()
	return nil
}

// marshalYAML writes the keys in a stable, readable order: the known
// top-level sections first, as config.example.yaml has them.
func marshalYAML(m map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(toNode(m)); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

var topOrder = []string{"server", "poll_interval", "poll_interval_idle", "aria2", "history",
	"slow_mode", "torrent", "remote", "desktop", "qbittorrent", "finish", "vpn", "routing",
	"migrated", "rules_enabled", "rules_speed_source", "rules"}

func toNode(v any) *yaml.Node {
	switch x := v.(type) {
	case map[string]any:
		n := &yaml.Node{Kind: yaml.MappingNode}
		keys := orderedKeys(x)
		for _, k := range keys {
			n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: k}, toNode(x[k]))
		}
		return n
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode}
		for _, item := range x {
			n.Content = append(n.Content, toNode(item))
		}
		return n
	}
	n := &yaml.Node{}
	_ = n.Encode(v)
	return n
}

func orderedKeys(m map[string]any) []string {
	var keys []string
	seen := map[string]bool{}
	if _, isTop := m["aria2"]; isTop {
		for _, k := range topOrder {
			if _, ok := m[k]; ok {
				keys = append(keys, k)
				seen[k] = true
			}
		}
	}
	for _, k := range pyx.SortedKeys(m) {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	return keys
}

// Get reads a dotted key; maps and lists come back as copies.
func (c *Config) Get(dotted string) any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, _ := pyx.Get(c.data, dotted)
	return pyx.DeepCopy(v)
}

// GetOr is Get with a default for a missing key (a present null stays nil).
func (c *Config) GetOr(dotted string, def any) any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := pyx.Get(c.data, dotted)
	if !ok {
		return def
	}
	return pyx.DeepCopy(v)
}

// Has reports whether a dotted key exists.
func (c *Config) Has(dotted string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := pyx.Get(c.data, dotted)
	return ok
}

// Str, Bool, Float, Int: typed reads with defaults, Python semantics.
func (c *Config) Str(dotted, def string) string {
	v := c.GetOr(dotted, nil)
	if v == nil {
		return def
	}
	return pyx.Str(v)
}

// Bool is bool(cfg.get(key, def)).
func (c *Config) Bool(dotted string, def bool) bool {
	v := c.GetOr(dotted, def)
	return pyx.Truthy(v)
}

// Float is float(cfg.get(key, def)).
func (c *Config) Float(dotted string, def float64) float64 {
	return pyx.FloatOr(c.GetOr(dotted, def), def)
}

// Int is int(cfg.get(key, def)).
func (c *Config) Int(dotted string, def int64) int64 {
	return pyx.IntOr(c.GetOr(dotted, def), def)
}

// Update runs fn with the live data and the user's own (saved) subset,
// under the lock. fn must not call other Config methods.
func (c *Config) Update(fn func(data, user map[string]any)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c.data, c.user)
}

// Section returns data[name] as a live map, creating it, for use inside Update.
func Section(holder map[string]any, name string) map[string]any {
	m, ok := holder[name].(map[string]any)
	if !ok {
		m = map[string]any{}
		holder[name] = m
	}
	return m
}

// Rules is a copy of the rule list.
func (c *Config) Rules() []any {
	v, _ := c.Get("rules").([]any)
	return v
}

// Public is the config for the UI, without the RPC secret or a password.
func (c *Config) Public() map[string]any {
	c.mu.RLock()
	data := pyx.CopyMap(c.data)
	c.mu.RUnlock()
	rpc := pyx.M(pyx.M(data["aria2"])["rpc"])
	if pyx.Truthy(rpc["secret"]) {
		rpc["secret"] = "***"
	} else {
		rpc["secret"] = ""
	}
	if qbt, ok := data["qbittorrent"].(map[string]any); ok && pyx.Truthy(qbt["password"]) {
		qbt["password"] = "***"
	}
	data["config_path"] = c.Path
	return data
}

// SetSaved sets section.key in both the live config and the saved subset
// (creating the section when it is missing or not a mapping), without saving.
func (c *Config) SetSaved(section string, values map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, holder := range []map[string]any{c.data, c.user} {
		sec := Section(holder, section)
		for k, v := range values {
			sec[k] = pyx.DeepCopy(v)
		}
	}
}

// SetRules replaces the rule list (live only; Save persists it).
func (c *Config) SetRules(rules []any) {
	c.mu.Lock()
	c.data["rules"] = rules
	c.mu.Unlock()
}
