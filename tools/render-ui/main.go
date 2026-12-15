// render-ui renders the extension's manager page to one self-contained HTML
// file. It captures the live JSON from a running manager over its socket and
// inlines the CSS/JS, with ManagerLink (the native-messaging connection, which
// only exists inside the extension) replaced by the captured fixtures. The
// result opens offline in any browser, headless ones included.
//
//	go run ./tools/render-ui --tab downloads --out /tmp/ui.html
//
// --fixtures FILE lays JSON responses (path -> body) over the captured ones; a
// key ending in /* adds its fields to every captured response under it.
// tools/render-ui/fixtures.json holds states the live manager rarely has.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/ipc"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func fetch(sock, path string) any {
	conn, err := net.DialTimeout("unix", sock, 10*time.Second)
	if err != nil {
		fmt.Printf("  warning: %s -> %v\n", path, err)
		return nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	req, _ := json.Marshal(map[string]any{"id": 1, "method": "GET", "path": path})
	if _, err := conn.Write(append(req, '\n')); err != nil {
		fmt.Printf("  warning: %s -> %v\n", path, err)
		return nil
	}
	line, err := bufio.NewReaderSize(conn, 1<<20).ReadBytes('\n')
	if err != nil {
		fmt.Printf("  warning: %s -> %v\n", path, err)
		return nil
	}
	var reply map[string]any
	if err := json.Unmarshal(line, &reply); err != nil {
		fmt.Printf("  warning: %s -> %v\n", path, err)
		return nil
	}
	if st, _ := reply["status"].(float64); st != 200 {
		fmt.Printf("  warning: %s -> status %v\n", path, reply["status"])
		return nil
	}
	return reply["body"]
}

func downloads(state any) []map[string]any {
	m, _ := state.(map[string]any)
	list, _ := m["downloads"].([]any)
	var out []map[string]any
	for _, d := range list {
		if dm, ok := d.(map[string]any); ok {
			out = append(out, dm)
		}
	}
	return out
}

func capture(sock string) map[string]any {
	fx := map[string]any{}
	for _, p := range []string{"/api/state", "/api/log", "/api/config", "/api/global/options", "/api/rules",
		"/api/routing", "/api/vpn", "/api/folders", "/api/remote/settings"} {
		fx[p] = fetch(sock, p)
	}
	for _, d := range downloads(fx["/api/state"]) {
		gid, _ := d["gid"].(string)
		if detail := fetch(sock, "/api/download/"+gid); detail != nil {
			fx["/api/download/"+gid] = detail
		}
	}
	return fx
}

func read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	return string(b)
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

func build(static string, fx map[string]any, tab string, expand bool, rule int) string {
	lib := filepath.Join(filepath.Dir(static), "lib")
	html := read(filepath.Join(static, "index.html"))
	firstGID := ""
	for _, d := range downloads(fx["/api/state"]) {
		if d["status"] == "active" {
			firstGID, _ = d["gid"].(string)
			break
		}
	}
	stub := `
const __FIXTURES = ` + js(fx) + `;
window.ManagerLink = {
  async call(method, path) {
    const body = __FIXTURES[path.split('?')[0]];
    return { status: body != null ? 200 : 404, body };
  },
  // Delivered synchronously: a headless browser screenshots on the load event,
  // and a timer would fire after the picture was already taken.
  subscribe(sub) {
    sub.onFrame('state', __FIXTURES['/api/state']);
    sub.onFrame('backlog', (__FIXTURES['/api/log'] || {}).events || []);
    return () => {};
  },
  errorText: (reply) => (reply.body && reply.body.error) || ` + "`HTTP ${reply.status}`" + `,
};
`
	driver := fmt.Sprintf(`
// Registered after app.js, so it runs after init() on the same event.
document.addEventListener('DOMContentLoaded', () => {
  const tab = %s;
  if (tab && tab !== 'downloads') switchTab(tab);
  if (%s) toggleDetail(%s);
  if (%d >= 0) setTimeout(() => { S.openRule = %d; renderRules(); }, 0);
});
`, js(tab), js(expand && firstGID != ""), js(firstGID), rule, rule)

	style := func(s string) string { return "<style>\n" + s + "\n</style>" }
	html = strings.Replace(html, `<link rel="stylesheet" href="../lib/design.css">`, style(read(filepath.Join(lib, "design.css"))), 1)
	html = strings.Replace(html, `<link rel="stylesheet" href="../lib/filetree.css">`, style(read(filepath.Join(lib, "filetree.css"))), 1)
	html = strings.Replace(html, `<link rel="stylesheet" href="style.css">`, style(read(filepath.Join(static, "style.css"))), 1)
	// Every page script inlined in order; link.js is the one replaced by the stub.
	for _, m := range regexp.MustCompile(`<script src="([^"]+)"></script>`).FindAllStringSubmatch(html, -1) {
		src := m[1]
		body := stub
		if src != "../lib/link.js" {
			body = read(filepath.Join(static, src))
		}
		html = strings.Replace(html, m[0], "<script>\n"+body+"\n</script>", 1)
	}
	return strings.Replace(html, "</body>", "<script>"+driver+"</script>\n</body>", 1)
}

func main() {
	_, self, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(self), "..", "..")
	sock := flag.String("socket", ipc.DefaultSocketPath(), "the manager's socket")
	out := flag.String("out", "/tmp/aria-download-manager-ui.html", "")
	tab := flag.String("tab", "downloads", "downloads|settings|rules|log")
	expand := flag.Bool("expand", false, "open the first active download's detail panel")
	rule := flag.Int("rule", -1, "open the Nth action's editor (with --tab rules)")
	var fixtures multi
	flag.Var(&fixtures, "fixtures", "a JSON file of {path: body} laid over the captured responses")
	flag.Parse()
	switch *tab {
	case "downloads", "settings", "rules", "log":
	default:
		fmt.Fprintln(os.Stderr, "error: --tab must be downloads, settings, rules or log")
		os.Exit(2)
	}

	fmt.Println("capturing from", *sock)
	fx := capture(*sock)
	for _, extra := range fixtures {
		var over map[string]any
		if err := json.Unmarshal([]byte(read(extra)), &over); err != nil {
			fmt.Fprintln(os.Stderr, "error:", extra, err)
			os.Exit(1)
		}
		for path, body := range over {
			// "/api/download/*" adds its fields to every captured detail.
			if prefix, ok := strings.CutSuffix(path, "*"); ok && strings.HasSuffix(path, "/*") {
				for key := range fx {
					if strings.HasPrefix(key, prefix) {
						merged, _ := fx[key].(map[string]any)
						if merged == nil {
							merged = map[string]any{}
						}
						for k, v := range body.(map[string]any) {
							merged[k] = v
						}
						fx[key] = merged
					}
				}
			} else {
				fx[path] = body
			}
		}
	}
	if fx["/api/state"] == nil {
		fmt.Println("error: could not read /api/state — is the manager running?")
		os.Exit(1)
	}
	html := build(filepath.Join(root, "extension", "manager"), fx, *tab, *expand, *rule)
	if err := os.WriteFile(*out, []byte(html), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s (%d bytes, %d download(s), tab=%s)\n", *out, len(html), len(downloads(fx["/api/state"])), *tab)
}
