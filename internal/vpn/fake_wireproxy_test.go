package vpn

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain: run as the fake wireproxy when started under that name.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "wireproxy" {
		fakeWireproxy(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

// fakeWireproxy answers /readyz on the -i address (503 while $FAKE_WG_DOWN
// exists) and logs its argv, which is all the manager asks of wireproxy.
func fakeWireproxy(args []string) {
	if f, err := os.OpenFile(os.Getenv("FAKE_WG_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.WriteString(strings.Join(args, " ") + "\n")
		f.Close()
	}
	addr := ""
	for i, a := range args {
		if a == "-i" && i+1 < len(args) {
			addr = args[i+1]
		}
	}
	_ = http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := os.Stat(os.Getenv("FAKE_WG_DOWN")); err == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = w.Write([]byte("{}"))
	}))
	os.Exit(1)
}

// fakeWireproxyAt links this test binary into dir as "wireproxy".
func fakeWireproxyAt(t *testing.T, dir string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "wireproxy")
	if err := os.Symlink(self, p); err != nil {
		t.Fatal(err)
	}
	return p
}
