package media

import (
	"math"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	master := strings.Join([]string{"#EXTM3U",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="audio/en.m3u8"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Japanese",LANGUAGE="ja",DEFAULT=NO,URI="audio/ja.m3u8"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=1400000,RESOLUTION=1280x720,FRAME-RATE=30.000,AUDIO="aud"`,
		"v/720.m3u8",
		`#EXT-X-STREAM-INF:BANDWIDTH=5200000,RESOLUTION=1920x1080,FRAME-RATE=59.940,AUDIO="aud"`,
		"v/1080.m3u8"}, "\n")
	p := Parse(master, "https://cdn.test/media/master.m3u8", "application/vnd.apple.mpegurl")
	if len(p.Variants) != 2 {
		t.Fatalf("HLS master yields one variant per stream: %v", p.AsDict())
	}
	if p.Variants[0].Quality() != "1080p60" || p.Variants[1].Quality() != "720p" {
		t.Errorf("variants come back best-first, frame rate in the name: %s %s", p.Variants[0].Quality(), p.Variants[1].Quality())
	}
	if p.Variants[1].URL != "https://cdn.test/media/v/720.m3u8" {
		t.Errorf("relative stream URLs resolve against the manifest: %s", p.Variants[1].URL)
	}
	if p.Variants[0].AudioURL != "https://cdn.test/media/audio/en.m3u8" {
		t.Errorf("the DEFAULT audio rendition is the one paired: %s", p.Variants[0].AudioURL)
	}
	if !p.Variants[0].NeedsAudio {
		t.Error("a variant naming an audio group is marked for muxing")
	}
	abs := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=854x480\nhttps://other.cdn/abs/480.m3u8"
	if u := Parse(abs, "https://cdn.test/a/master.m3u8", "").Variants[0].URL; u != "https://other.cdn/abs/480.m3u8" {
		t.Errorf("an absolute stream URL is left alone: %s", u)
	}
	seg := Parse("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:9.0,\ns1.ts\n#EXT-X-ENDLIST", "https://cdn.test/v/720.m3u8", "")
	if len(seg.Variants) != 1 || !strings.HasSuffix(seg.Variants[0].URL, "720.m3u8") {
		t.Error("a media playlist is itself one variant")
	}
	mpd := `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static">` +
		`<Period><AdaptationSet contentType="video" mimeType="video/mp4" frameRate="30000/1001">` +
		`<Representation id="v1" bandwidth="800000" width="854" height="480"><BaseURL>video/480.mp4</BaseURL></Representation>` +
		`<Representation id="v2" bandwidth="3000000" width="1920" height="1080"><BaseURL>video/1080.mp4</BaseURL></Representation></AdaptationSet>` +
		`<AdaptationSet contentType="audio" mimeType="audio/mp4" lang="en">` +
		`<Representation id="a1" bandwidth="128000"><BaseURL>audio/lo.m4a</BaseURL></Representation>` +
		`<Representation id="a2" bandwidth="256000"><BaseURL>audio/hi.m4a</BaseURL></Representation>` +
		`</AdaptationSet></Period></MPD>`
	d := Parse(mpd, "https://cdn.test/dash/manifest.mpd", "application/dash+xml")
	if len(d.Variants) != 2 {
		t.Fatalf("MPD yields the video representations: %v", d.AsDict())
	}
	for _, v := range d.Variants {
		if !v.NeedsAudio {
			t.Error("DASH video is always paired with audio to mux")
		}
	}
	if d.Variants[0].AudioURL != "https://cdn.test/dash/audio/hi.m4a" {
		t.Errorf("the best audio representation wins: %s", d.Variants[0].AudioURL)
	}
	if fr := d.Variants[0].FrameRate; fr == nil || math.Round(*fr*100)/100 != 29.97 {
		t.Error("a fractional frame rate is read")
	}
	if u := Parse(strings.Replace(mpd, `type="static"`, `type="dynamic"`, 1), "https://cdn.test/m.mpd", "application/dash+xml").Unsupported; u != "live stream" {
		t.Errorf("a live MPD says so rather than pretending: %q", u)
	}
	if KindFor("https://x/stream?id=9", "application/vnd.apple.mpegurl") != "hls" {
		t.Error("content type beats the URL when they disagree")
	}
	if KindFor("https://x/a.mpd", "") != "dash" {
		t.Error("a URL alone is enough when the type is missing")
	}
	if KindFor("https://x/p.html", "text/html") != "unknown" {
		t.Error("a web page is not media")
	}
	if Parse("#EXTM3U\n#EXTINF:1,\ns.ts", "https://x/weird", "text/plain").Kind != "hls" {
		t.Error("a manifest is recognised from its body when the type lies")
	}
	if n := SuggestedName("https://x/master.m3u8", "My Video", 1080); n != "My Video_1080p.mp4" {
		t.Errorf("filenames are built from the title and height: %s", n)
	}
	if strings.Contains(SuggestedName("https://x/m.m3u8", "a/b:c", 0), "/") {
		t.Error("filenames drop characters a filesystem would refuse")
	}
}
