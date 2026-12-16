package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func readYAML(t *testing.T, path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := yaml.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func sub(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		m, _ = m[k].(map[string]any)
	}
	return m
}

func TestConfig(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	_ = os.WriteFile(path, []byte("server:\n  socket: /tmp/custom.sock\naria2:\n  options:\n    split: 32\n"), 0o644)
	cfg, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	check(t, "user values win", cfg.Get("server.socket") == "/tmp/custom.sock")
	check(t, "defaults fill the gaps", cfg.View().PollInterval == 1.0)
	check(t, "nested user options merge, not replace",
		cfg.Get("aria2.options.split") == "32" && cfg.Get("aria2.options.continue") == "false")

	old := filepath.Join(dir, "old.yaml")
	_ = os.WriteFile(old, []byte("aria2:\n  options:\n    continue: \"true\"\n    split: 4\n"), 0o644)
	migrated, _ := New(old)
	saved := readYAML(t, old)
	_, cont := sub(saved, "aria2", "options")["continue"]
	check(t, "continue from the old example config is switched off",
		migrated.Get("aria2.options.continue") == "false" && !cont && sub(saved, "aria2", "options")["split"] == 4, saved)
	var marks []string
	for _, m := range saved["migrated"].([]any) {
		marks = append(marks, m.(string))
	}
	check(t, "the switch-off is recorded", slices.Contains(marks, "continue-off"))
	sub(saved, "aria2", "options")["continue"] = "true"
	raw, _ := yaml.Marshal(saved)
	_ = os.WriteFile(old, raw, 0o644)
	again, _ := New(old)
	check(t, "turned on again afterwards, it stays on", again.Get("aria2.options.continue") == "true")
	check(t, "paths expanded", !strings.HasPrefix(cfg.View().Aria2.SessionFile, "~"))
	check(t, "managed mode generates an RPC secret", len(cfg.View().Aria2.Secret) > 10)

	cfg.SetRules([]any{map[string]any{"name": "only", "enabled": false,
		"when": map[string]any{"speed_below": 1}, "action": "log_only"}})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	reread := readYAML(t, path)
	check(t, "save() persists rules", reread["rules"].([]any)[0].(map[string]any)["name"] == "only")
	check(t, "save() keeps unrelated user keys", sub(reread, "server")["socket"] == "/tmp/custom.sock")
	js, _ := json.Marshal(reread["aria2"])
	check(t, "save() does not write the generated secret", !strings.Contains(string(js), "secret"), string(js))
}

func TestView(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	_ = os.WriteFile(path, []byte(`poll_interval_idle:
aria2:
  managed: false
  rpc: {port: "6900"}
  options: {dir: /dl, seed-time: 0}
history: {max_entries: -4}
torrent: {max_active: "x", max_active_seeding: 2}
remote: {relay: "  r  ", connections: 0, join_port: "nope"}
media: {max_parallel: 0}
finish: {shutdown_command: [], suspend_command: [loginctl, suspend]}
vpn: {sites: [a.com, 5]}
`), 0o644)
	cfg, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	v := cfg.View()
	check(t, "a null value takes the reader's default", v.PollIntervalIdle == 5.0, v.PollIntervalIdle)
	check(t, "a quoted number reads as a number", v.Aria2.Port == 6900 && v.Aria2.PortText == "6900", v.Aria2.Port)
	check(t, "options read as text", v.Aria2.Dir() == "/dl" && v.Aria2.Opt("seed-time", "x") == "0" &&
		v.Aria2.Opt("missing", "d") == "d")
	check(t, "a negative history cap reads 0", v.History.MaxEntries == 0)
	check(t, "queue limits: invalid 0, valid kept, unset absent",
		v.Torrent.Queue["max_active"] == 0 && v.Torrent.Queue["max_active_seeding"] == 2, v.Torrent.Queue)
	check(t, "remote: trimmed, empty falls back", v.Remote.Relay == "r" && v.Remote.Connections == 8 &&
		v.Remote.JoinPort == nil && v.Remote.Enabled)
	check(t, "media parallel 0 falls back to 2", v.MediaMaxParallel == 2)
	_, hasShutdown := v.Finish.Commands["shutdown"]
	check(t, "an empty command is unset", !hasShutdown &&
		slices.Equal(v.Finish.Commands["suspend"], []string{"loginctl", "suspend"}))
	check(t, "sites as text", slices.Equal(v.VPN.Sites, []string{"a.com", "5"}), v.VPN.Sites)
	check(t, "the view is cached", cfg.View() == v)
	cfg.SetSaved("vpn", map[string]any{"enabled": true})
	check(t, "a saved change rebuilds it", cfg.View() != v && cfg.View().VPN.Enabled)
	cfg.Update(func(data, _ map[string]any) { data["rules_enabled"] = false })
	check(t, "so does an update", !cfg.View().RulesEnabled)
}
