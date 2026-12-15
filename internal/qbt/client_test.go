package qbt

import (
	"encoding/base32"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/torrentkit"
)

func TestHelpers(t *testing.T) {
	check := func(name string, ok bool, detail ...any) {
		t.Helper()
		if !ok {
			t.Errorf("FAIL %s %v", name, detail)
		}
	}
	h := "c12fe1c06bba254a9dc9f519b335aa7c1367a88a"
	check("hex magnet hash", MagnetHash("magnet:?xt=urn:btih:"+strings.ToUpper(h)+"&dn=x") == h)
	raw, _ := hex.DecodeString(h)
	check("base32 magnet hash", MagnetHash("magnet:?xt=urn:btih:"+base32.StdEncoding.EncodeToString(raw)) == h)
	check("v2-only magnet hash is cut to 40", MagnetHash("magnet:?xt=urn:btmh:1220"+strings.Repeat("a", 64)) == strings.Repeat("a", 40))
	check("no hash in a bare magnet", MagnetHash("magnet:?dn=nothing") == "")
	check("qBittorrent's 'never' times are none", stamp(int64(-1)) == nil && stamp(int64(0)) == nil &&
		stamp(int64(4294967295)) == nil && stamp(int64(1700000000)) == int64(1700000000), stamp(int64(1700000000)))

	torrent, infoHash := torrentkit.Make("pack", torrentkit.File{Path: "a.bin", Data: []byte(strings.Repeat("a", 100))},
		torrentkit.File{Path: "b.bin", Data: []byte(strings.Repeat("b", 50))})
	got, err := TorrentHash(torrent)
	check("torrent hash is SHA-1 of the info dict", err == nil && got == infoHash, got, err)
	check("a page is not a torrent", !LooksLikeTorrent([]byte("<html>login</html>")))
	check("torrent links recognised", IsTorrentURL("https://x.org/a/file.torrent?k=1") && !IsTorrentURL("https://x.org/a/file.zip"))
	check("speeds parsed like aria2", ParseSpeed("2M") == 2*1024*1024 && ParseSpeed("500K") == 500*1024 &&
		ParseSpeed("0") == 0 && ParseSpeed("1234") == 1234)
	both := true
	for level := int64(0); level < 4; level++ {
		both = both && FromQBPriority(ToQBPriority(level)) == level
	}
	check("priority levels map both ways", both)
	check("qBittorrent's 'mixed' priority 4 reads as normal", FromQBPriority(4) == 1)
	var states []string
	for _, s := range []string{"downloading", "pausedDL", "stoppedUP", "queuedDL", "missingFiles"} {
		states = append(states, StatusOf(s))
	}
	check("states map to aria2 statuses", strings.Join(states, ",") == "active,paused,complete,waiting,error", states)
	b := Bucketize([]any{int64(2), int64(2), int64(1), int64(0)}, 2)
	check("piece states bucketed", len(b) == 2 && b[0] == 100 && b[1] == 25, b)

	conf := filepath.Join(t.TempDir(), "ini", "qBittorrent.conf")
	_ = os.MkdirAll(filepath.Dir(conf), 0o755)
	_ = os.WriteFile(conf, []byte("[Preferences]\nWebUI\\Port=1\nOther=keep\n[BitTorrent]\nSession\\X=1\n"), 0o644)
	err = EnsureINI(conf, []string{"Preferences", "LegalNotice"}, map[string][][2]string{
		"Preferences": {{"WebUI\\Port", "8089"}, {"WebUI\\LocalHostAuth", "false"}},
		"LegalNotice": {{"Accepted", "true"}}})
	text, _ := os.ReadFile(conf)
	s := string(text)
	check("ini keys set, the rest kept", err == nil && strings.Contains(s, "WebUI\\Port=8089") &&
		strings.Contains(s, "Other=keep") && strings.Contains(s, "Session\\X=1") &&
		strings.Contains(s, "WebUI\\LocalHostAuth=false") && strings.Contains(s, "[LegalNotice]\nAccepted=true") &&
		!strings.Contains(s, "WebUI\\Port=1\n"), s)
}
