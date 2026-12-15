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
	check(t, "defaults fill the gaps", cfg.Float("poll_interval", 0) == 1.0)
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
	check(t, "paths expanded", !strings.HasPrefix(cfg.Str("aria2.session_file", ""), "~"))
	check(t, "managed mode generates an RPC secret", len(cfg.Str("aria2.rpc.secret", "")) > 10)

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
