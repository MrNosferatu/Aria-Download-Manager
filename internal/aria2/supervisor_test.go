package aria2

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func load(t *testing.T, path string, data map[string]any) *config.Config {
	t.Helper()
	raw, _ := yaml.Marshal(data)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSupervisorArgv(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	cfg := load(t, filepath.Join(dir, "argv.yaml"), map[string]any{
		"aria2": map[string]any{
			"binary":       "/bin/sh",
			"rpc":          map[string]any{"host": "127.0.0.1", "port": 6801, "secret": "s3cret"},
			"session_file": filepath.Join(dir, "aria2.session"),
			"log_file":     filepath.Join(dir, "aria2.log"),
			"options":      map[string]any{"dir": filepath.Join(dir, "dl"), "split": 8, "continue": true},
			"extra_args":   []any{"--bt-tracker=udp://t.example:1337"},
		},
		"migrated": []any{"continue-off"},
	})
	sup := NewSupervisor(cfg, New("127.0.0.1", 6801, "", 0), nil)
	argv, err := sup.BuildArgv()
	if err != nil {
		t.Fatal(err)
	}
	has := func(a string) bool { return slices.Contains(argv, a) }
	joined := strings.Join(argv, " ")
	check(t, "rpc is enabled", has("--enable-rpc=true"))
	check(t, "rpc bound to loopback only", has("--rpc-listen-all=false"))
	check(t, "rpc port passed", has("--rpc-listen-port=6801"))
	check(t, "secret passed", has("--rpc-secret=s3cret"))
	check(t, "session saving enabled", has("--save-session-interval=30"))
	check(t, "options rendered as flags", has("--split=8") && has("--continue=true"), argv)
	check(t, "bools stringified, not Python-cased", !strings.Contains(joined, "--continue=True"))
	check(t, "extra_args appended last", argv[len(argv)-1] == "--bt-tracker=udp://t.example:1337")
	st, err := os.Stat(filepath.Join(dir, "dl"))
	check(t, "download dir created", err == nil && st.IsDir())
	check(t, "no input-file flag when there is no session yet", !strings.Contains(joined, "--input-file"))
	_ = os.WriteFile(filepath.Join(dir, "aria2.session"), []byte("# session\n"), 0o644)
	argv, _ = sup.BuildArgv()
	check(t, "input-file added once a session exists",
		slices.ContainsFunc(argv, func(a string) bool { return strings.HasPrefix(a, "--input-file=") }))
	cfg.Update(func(data, _ map[string]any) {
		config.Section(data, "aria2")["binary"] = "definitely-not-a-real-binary-xyz"
	})
	_, err = sup.BuildArgv()
	check(t, "missing binary raises a helpful error", err != nil && strings.Contains(err.Error(), "not found in PATH"), err)
}

func TestDownloadOnlyMigration(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "stray.yaml")
	cfg := load(t, path, map[string]any{
		"aria2": map[string]any{"managed": true, "binary": "/bin/sh",
			"options": map[string]any{"download-only": "true", "dir": dir}},
	})
	_, stray := cfg.Get("aria2.options").(map[string]any)["download-only"]
	check(t, "the stray option is taken out of aria2's options", !stray)
	check(t, "and becomes the manager's own setting", cfg.Get("torrent.download_only") == true)
	argv, err := NewSupervisor(cfg, nil, nil).BuildArgv()
	if err != nil {
		t.Fatal(err)
	}
	check(t, "so aria2c is never given it", !strings.Contains(strings.Join(argv, " "), "download-only"))
	check(t, "and starts with uploads at the floor", slices.Contains(argv, "--max-overall-upload-limit=1"), argv)
	cfg.Update(func(data, _ map[string]any) {
		data["slow_mode"] = map[string]any{"enabled": true, "download_limit": "200K"}
	})
	argv, _ = NewSupervisor(cfg, nil, nil).BuildArgv()
	n := 0
	for _, a := range argv {
		if strings.HasPrefix(a, "--max-overall-download-limit=") {
			n++
		}
	}
	check(t, "slow mode starts aria2c at the slow limit", slices.Contains(argv, "--max-overall-download-limit=200K") && n == 1, argv)
	raw, _ := os.ReadFile(path)
	var rewritten map[string]any
	_ = yaml.Unmarshal(raw, &rewritten)
	opts := rewritten["aria2"].(map[string]any)["options"].(map[string]any)
	_, still := opts["download-only"]
	check(t, "the config file itself is repaired",
		!still && rewritten["torrent"].(map[string]any)["download_only"] == true, string(raw))
}
