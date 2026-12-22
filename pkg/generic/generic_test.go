package generic

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() { retryWait = 5 * time.Millisecond }

const mp4Head = "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2"

// site serves pages by path. Paths ending in a media extension answer with a
// small file of that type.
func site(t *testing.T, pages map[string]string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := pages[r.URL.Path]; ok {
			fmt.Fprint(w, strings.ReplaceAll(body, "HOST", r.Host))
			return
		}
		if _, ok := mediaExts[urlExt(r.URL.Path)]; ok && !strings.Contains(r.URL.Path, "missing") {
			http.ServeContent(w, r, r.URL.Path, time.Time{}, strings.NewReader(mp4Head+strings.Repeat("x", 5000)))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

const mediaPlaylist = "#EXTM3U\n#EXTINF:4,\na.ts\n#EXTINF:6,\nb.ts\n#EXT-X-ENDLIST\n"

func TestFind(t *testing.T) {
	pages := map[string]string{
		"/v.m3u8":     mediaPlaylist,
		"/live.m3u8":  "#EXTM3U\n#EXTINF:4,\na.ts\n",
		"/video-tag":  `<title>A &amp; B</title><video poster="p.jpg"><source src="hd.mp4" type="video/mp4" label="1080p"><source src="sd.mp4" type="video/mp4" label="480p"></video>`,
		"/two-tags":   `<video src="/one.mp4"></video><audio controls src="/two.mp3"></audio>`,
		"/base":       `<base href="/media/"><video src="clip.mp4"></video>`,
		"/decoration": `<video autoplay loop muted src="bg.mp4"></video><iframe src="/embed/1" allowfullscreen></iframe>`,
		"/embed/1":    `<title>Inner</title><script>jwplayer("p").setup({file: "/real.mp4", title: 'It\'s real', image: img + ".jpg"});</script>`,
		"/jw":         `<script>jwplayer('x').setup({playlist: [{sources: [{file: "/v.m3u8", type: "hls"}, {file: "/v.mp4", label: "720p"}], title: "One"}, {file: "/2.mp4", title: "Two"}]})</script>`,
		"/videojs":    `<script>var p = videojs('v', {}); p.src([{src: '/a.mp4', type: 'video/mp4', res: 720}]);</script>`,
		"/file-field": `<script>player({"file":"http:\/\/HOST\/x.mp4?a=1\u0026b=2"})</script>`,
		"/json-ld":    `<title>Page</title><script type="application/ld+json">{"@context":"https://schema.org","@graph":[{"@type":"VideoObject","name":"Named","duration":"PT1M5S","contentUrl":"/ld.mp4","author":{"name":"Someone"}}]}</script>`,
		"/og":         `<meta property="og:title" content="Card"><meta property="og:video" content="http://HOST/og.mp4">`,
		"/fallback":   `<video src="/missing.mp4"></video><meta property="og:video" content="http://HOST/og.mp4">`,
		"/refresh":    `<meta http-equiv="refresh" content="0; url=/og">`,
		"/loose":      `<script>window.config = {"cdn":["http:\/\/HOST\/v.m3u8"], "preview": "http://HOST/preview.mp4"}</script>`,
		"/qualities":  `<a href="http://HOST/clip-720p.mp4"></a><a href="http://HOST/clip-1080p.mp4"></a>`,
		"/youtube":    `<iframe src="https://www.youtube.com/embed/aqz-KE-bpKQ?rel=0"></iframe>`,
		"/embedly":    `<iframe src="//cdn.embedly.com/widgets/media.html?src=https%3A%2F%2Fwww.youtube.com%2Fembed%2Faqz-KE-bpKQ%3Ffeature"></iframe>`,
		"/plyr":       `<div data-plyr-provider="youtube" data-plyr-embed-id="https://youtu.be/aqz-KE-bpKQ"></div>`,
		"/feed":       `<?xml version="1.0"?><rss><channel><title>Cast</title><item><title>Ep 2</title><itunes:duration>1:02:03</itunes:duration><enclosure url="/2.mp3" type="audio/mpeg"/></item><item><title>Ep 1</title><enclosure url="/1.mp3" type="audio/mpeg"/></item></channel></rss>`,
		"/nothing":    `<title>Text</title><p>hello</p><img src="a.jpg">`,
		"/live":       `<script>var o = {file: "/live.m3u8"}</script>`,
	}
	s := site(t, pages)

	type entry struct {
		title, youtube, best string
		formats              int
	}
	cases := []struct {
		path string
		want []entry
	}{
		{"/video-tag", []entry{{"A & B", "", "/hd.mp4", 2}}},
		{"/two-tags", []entry{{"one", "", "/one.mp4", 1}, {"two", "", "/two.mp3", 1}}},
		{"/base", []entry{{"clip", "", "/media/clip.mp4", 1}}},
		{"/decoration", []entry{{"It's real", "", "/real.mp4", 1}}},
		{"/jw", []entry{{"One", "", "/v.mp4", 2}, {"Two", "", "/2.mp4", 1}}},
		{"/videojs", []entry{{"a", "", "/a.mp4", 1}}},
		{"/file-field", []entry{{"x", "", "/x.mp4?a=1&b=2", 1}}},
		{"/json-ld", []entry{{"Named", "", "/ld.mp4", 1}}},
		{"/og", []entry{{"Card", "", "/og.mp4", 1}}},
		{"/fallback", []entry{{"og", "", "/og.mp4", 1}}},
		{"/refresh", []entry{{"Card", "", "/og.mp4", 1}}},
		{"/loose", []entry{{"v", "", "/v.m3u8", 1}}},
		{"/qualities", []entry{{"clip-720p", "", "/clip-1080p.mp4", 2}}},
		{"/youtube", []entry{{"", "aqz-KE-bpKQ", "", 0}}},
		{"/embedly", []entry{{"", "aqz-KE-bpKQ", "", 0}}},
		{"/plyr", []entry{{"", "aqz-KE-bpKQ", "", 0}}},
		{"/feed", []entry{{"Ep 2", "", "/2.mp3", 1}, {"Ep 1", "", "/1.mp3", 1}}},
		{"/v.m3u8", []entry{{"v", "", "/v.m3u8", 1}}},
		{"/some/clip.mp4", []entry{{"clip", "", "/some/clip.mp4", 1}}},
	}
	for _, c := range cases {
		t.Run(strings.TrimPrefix(c.path, "/"), func(t *testing.T) {
			client := NewClient(4)
			page, err := client.Find(context.Background(), s.URL+c.path)
			if err != nil {
				t.Fatal(err)
			}
			var got []entry
			for _, e := range page.Entries {
				m, err := client.Media(context.Background(), e)
				if err != nil {
					t.Fatal(err)
				}
				g := entry{title: m.Title, youtube: m.YouTube, formats: len(m.Formats)}
				if best := append(m.VideoFormats(), m.AudioFormats()...); len(best) > 0 {
					g.best = strings.TrimPrefix(best[0].File+best[0].HLS, s.URL)
				}
				got = append(got, g)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}

	for path, want := range map[string]error{"/nothing": ErrNoMedia, "/live": ErrLive, "/live.m3u8": ErrLive} {
		if _, err := NewClient(4).Find(context.Background(), s.URL+path); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", path, err, want)
		}
	}
	var se *StatusError
	if _, err := NewClient(4).Find(context.Background(), s.URL+"/404"); !errors.As(err, &se) || se.Code != 404 {
		t.Errorf("missing page: got %v", err)
	}
}

func TestIsURL(t *testing.T) {
	for in, want := range map[string]bool{
		"https://example.com/x": true, "HTTP://example.com": true, "example.com/video": true, "example.com": true,
		"aqz-KE-bpKQ": false, "file:///etc/passwd": false, "ftp://example.com": false, "hello world": false, "": false,
	} {
		if got := IsURL(in); got != want {
			t.Errorf("IsURL(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestPlayerData(t *testing.T) {
	for in, want := range map[string]string{
		"https://cdn.jwplayer.com/players/AbCd1234-xyz.html":                               "https://cdn.jwplayer.com/v2/media/AbCd1234",
		"https://fast.wistia.net/embed/iframe/abcdefghij?a=b":                              "https://fast.wistia.com/embed/medias/abcdefghij.m3u8",
		"https://vimeo.com/123456":                                                         "https://player.vimeo.com/video/123456",
		"https://customer-x1.cloudflarestream.com/eaef9dea5159cf968be84241b5cedfe7/iframe": "https://videodelivery.net/eaef9dea5159cf968be84241b5cedfe7/manifest/video.m3u8",
		"https://example.com/video/1":                                                      "https://example.com/video/1",
	} {
		if got := playerData(in); got != want {
			t.Errorf("playerData(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestParseJS(t *testing.T) {
	v, ok := parseJS(`{ // comment
		a: 1, 'b': "x\u0041\/", "c": [true, null, foo(1, [2]), 'z',], d: {e: .5}, f: function(a, b) { return {a: 1}; },
		method() { return 1 }, short, g: "a" + b, /* , */ h: !0, i: ` + "`t`" + ` } trailing`)
	want := map[string]any{"a": 1.0, "b": "xA/", "c": []any{true, nil, nil, "z"}, "d": map[string]any{"e": .5}, "f": nil, "g": nil, "h": true, "i": "t"}
	if !ok || !reflect.DeepEqual(v, want) {
		t.Errorf("got %#v, %v", v, ok)
	}
	for _, bad := range []string{``, `{`, `{"a":`, `["x"`, `{"a": "x`, `/*`} {
		if v, ok := parseJS(bad); ok {
			t.Errorf("parseJS(%q) = %v, want failure", bad, v)
		}
	}
}

func FuzzPage(f *testing.F) {
	f.Add(`{a: [1, 'x'], b() {}, c: "\u00`)
	f.Add(`<video src="a.mp4"><source src=b.mp4></video><script>jwplayer("a").setup({file: "x.mp4"})</script>`)
	f.Add("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"a,b\"\nx\n#EXTINF:1,\n#EXT-X-BYTERANGE:1@2\ny\n#EXT-X-ENDLIST")
	f.Add(`<MPD mediaPresentationDuration="PT1M"><Period><AdaptationSet mimeType="video/mp4"><SegmentTemplate media="$Number%05d$.m4s" duration="1"/><Representation id="1"/></AdaptationSet></Period></MPD>`)
	base, _ := url.Parse("https://example.com/a/b")
	f.Fuzz(func(t *testing.T, s string) {
		start := time.Now()
		defer func() {
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("took %v", d)
			}
		}()
		parseJS(s)
		d := newDocument(s, base)
		d.embeds()
		d.iframes()
		d.players()
		d.linkedData()
		d.cards(d.metas())
		d.loose()
		hlsFormats(s, base, "")
		parseMediaPlaylist(s, base)
		parseMPD(s, base, "")
		parseFeed(s, base)
	})
}

func TestMasterPlaylist(t *testing.T) {
	base, _ := url.Parse("https://example.com/hls/master.m3u8?token=1")
	formats, err := hlsFormats(`#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="English",DEFAULT=YES,URI="audio/en.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="French",DEFAULT=NO,URI="audio/fr.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",URI="subs.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=900000,AVERAGE-BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401e,mp4a.40.2",AUDIO="aac"
360.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=9000000,RESOLUTION=1920x1080,FRAME-RATE=59.940,CODECS="hvc1.2.4.L123,mp4a.40.2",AUDIO="aac",VIDEO-RANGE=PQ
1080.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=9000000,RESOLUTION=1920x1080,FRAME-RATE=59.940,CODECS="avc1.640028,mp4a.40.2",AUDIO="aac"
1080-avc.m3u8
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI="iframes.m3u8"
`, base, "ref")
	if err != nil {
		t.Fatal(err)
	}
	m := &Media{Formats: formats}
	var got []string
	for _, f := range m.VideoFormats() {
		got = append(got, fmt.Sprintf("%s %s %d %v", f.Resolution(), f.VideoCodec, f.Bitrate, m.Split(f)))
	}
	want := []string{"1080p60 h264 9000000 true", "1080p60 HDR10 hevc 9000000 true", "360p h264 800000 true"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	audio := m.AudioFor(m.VideoFormats()[0])
	if len(audio) != 2 || audio[0].Language != "English" || audio[0].AudioCodec != "aac" || audio[0].HLS != "https://example.com/hls/audio/en.m3u8" {
		t.Errorf("audio: %+v", audio)
	}
}

// Dolby audio comes last: it needs the right player, and its bitrate would
// otherwise make it the default.
func TestDolbyLast(t *testing.T) {
	base, _ := url.Parse("https://example.com/m.m3u8")
	formats, err := hlsFormats(`#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a1",NAME="English",URI="aac.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a2",NAME="English",URI="ac3.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=6300000,RESOLUTION=1920x1080,CODECS="avc1.640028,ac-3",AUDIO="a2"
v.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2",AUDIO="a1"
v.m3u8
`, base, "")
	if err != nil {
		t.Fatal(err)
	}
	m := &Media{Formats: formats}
	if a := m.AudioFor(m.VideoFormats()[0]); len(a) != 1 || a[0].AudioCodec != "aac" || m.AudioFormats()[0].AudioCodec != "aac" {
		t.Errorf("got %+v", a)
	}
}

func TestMediaPlaylist(t *testing.T) {
	base, _ := url.Parse("https://example.com/v/index.m3u8")
	p, err := parseMediaPlaylist(`#EXTM3U
#EXT-X-MEDIA-SEQUENCE:7
#EXT-X-MAP:URI="all.mp4",BYTERANGE="100@0"
#EXT-X-KEY:METHOD=AES-128,URI="k"
#EXTINF:2.5,
#EXT-X-BYTERANGE:50@100
all.mp4
#EXTINF:2.5,
#EXT-X-BYTERANGE:60
all.mp4
#EXT-X-KEY:METHOD=NONE
#EXTINF:1,
/other.mp4
#EXT-X-ENDLIST`, base)
	if err != nil {
		t.Fatal(err)
	}
	if !p.fmp4 || p.duration != 6*time.Second || len(p.segments) != 4 {
		t.Fatalf("got %+v", p)
	}
	s := p.segments
	if s[0].key != nil || s[0].Len != 100 || s[1].Off != 100 || s[1].Len != 50 || s[2].Off != 150 || s[2].Len != 60 || s[3].Len != 0 || s[3].URL != "https://example.com/other.mp4" {
		t.Errorf("segments: %+v", s)
	}
	if s[1].key == nil || s[1].key.iv[15] != 7 || s[2].key.iv[15] != 8 || s[3].key != nil {
		t.Error("the default IV must be the media sequence number")
	}

	for text, want := range map[string]error{
		"#EXTM3U\n#EXTINF:1,\na.ts": ErrLive,
		"#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://x\"\n#EXTINF:1,\na.ts\n#EXT-X-ENDLIST": ErrDRM,
	} {
		if _, err := parseMediaPlaylist(text, base); !errors.Is(err, want) {
			t.Errorf("got %v, want %v", err, want)
		}
	}
}

func TestMPD(t *testing.T) {
	base, _ := url.Parse("https://example.com/d/manifest.mpd")
	parse := func(body string) ([]Format, time.Duration, error) {
		return parseMPD(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT10S"><Period>`+body+`</Period></MPD>`, base, "")
	}
	formats, dur, err := parse(`
	<AdaptationSet mimeType="video/mp4" frameRate="30000/1001"><SegmentTemplate timescale="1000" duration="4000" startNumber="0" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Number%03d$.m4s"/>
		<Representation id="v1" bandwidth="800000" width="1280" height="720" codecs="avc1.64001f"/></AdaptationSet>
	<AdaptationSet mimeType="audio/mp4" lang="en"><SegmentTemplate timescale="10" initialization="a/i.mp4" media="a/$Time$.m4s"><SegmentTimeline><S t="5" d="40" r="1"/><S d="20"/></SegmentTimeline></SegmentTemplate>
		<Representation id="a1" bandwidth="64000" codecs="mp4a.40.2"/></AdaptationSet>
	<AdaptationSet mimeType="audio/webm"><Representation id="a2" bandwidth="96000" codecs="opus"><BaseURL>audio.webm</BaseURL><SegmentBase indexRange="0-9"/></Representation></AdaptationSet>`)
	if err != nil || dur != 10*time.Second || len(formats) != 3 {
		t.Fatalf("got %d formats, %v, %v", len(formats), dur, err)
	}
	urls := func(f Format) (out []string) {
		for _, s := range f.Segments {
			out = append(out, strings.TrimPrefix(s.URL, "https://example.com/d/"))
		}
		return out
	}
	if got, want := urls(formats[0]), []string{"v1/init.mp4", "v1/000.m4s", "v1/001.m4s", "v1/002.m4s"}; !reflect.DeepEqual(got, want) {
		t.Errorf("numbered segments: %q", got)
	}
	if got, want := urls(formats[1]), []string{"a/i.mp4", "a/5.m4s", "a/45.m4s", "a/85.m4s"}; !reflect.DeepEqual(got, want) {
		t.Errorf("timeline segments: %q", got)
	}
	if formats[2].File != "https://example.com/d/audio.webm" || formats[2].Ext != "webm" || formats[0].Size != 1_000_000 {
		t.Errorf("got %+v", formats[2])
	}
	if _, _, err := parse(`<AdaptationSet mimeType="video/mp4"><ContentProtection schemeIdUri="urn:x"/><Representation id="1"><BaseURL>a.mp4</BaseURL></Representation></AdaptationSet>`); !errors.Is(err, ErrDRM) {
		t.Errorf("protected: got %v", err)
	}
}

// fetchAll downloads a format and returns the bytes.
func fetchAll(t *testing.T, f Format, conns int) ([]byte, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out")
	var last, total int64
	_, err := NewClient(conns).Download(context.Background(), []Job{{Format: f, Path: path}}, func(d, n int64) { last, total = d, n })
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if last != int64(len(b)) || total != last {
		t.Errorf("progress ended at %d of %d for %d bytes", last, total, len(b))
	}
	return b, nil
}

func TestDownloadFile(t *testing.T) {
	data := make([]byte, 20<<20+123)
	rand.New(rand.NewSource(1)).Read(data)
	var open, peak, requests atomic.Int64
	serve := func(h func(w http.ResponseWriter, r *http.Request, n int64)) Format {
		requests.Store(0)
		peak.Store(0)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			o := open.Add(1)
			defer open.Add(-1)
			for p := peak.Load(); o > p && !peak.CompareAndSwap(p, o); p = peak.Load() {
			}
			h(w, r, requests.Add(1))
		}))
		t.Cleanup(s.Close)
		return Format{File: s.URL + "/f.mp4", Ext: "mp4"}
	}
	ranged := func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f.mp4", time.Time{}, bytes.NewReader(data))
	}
	check := func(name string, f Format, conns int) {
		t.Helper()
		b, err := fetchAll(t, f, conns)
		if err != nil || !bytes.Equal(b, data) {
			t.Errorf("%s: %d bytes, equal %v, %v", name, len(b), bytes.Equal(b, data), err)
		}
	}

	check("ranges", serve(func(w http.ResponseWriter, r *http.Request, _ int64) { ranged(w, r) }), 8)
	if n := requests.Load(); n < 8 || n > 40 {
		t.Errorf("used %d requests", n)
	}
	check("one connection", serve(func(w http.ResponseWriter, r *http.Request, _ int64) { ranged(w, r) }), 1)
	check("no ranges", serve(func(w http.ResponseWriter, r *http.Request, _ int64) { w.Write(data) }), 8)
	if n := requests.Load(); n != 1 {
		t.Errorf("a server without ranges got %d requests", n)
	}
	check("connections that drop", serve(func(w http.ResponseWriter, r *http.Request, n int64) {
		if n%3 == 0 {
			var from, to int
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
			w.Header().Set("Content-Length", fmt.Sprint(to-from+1))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[from : from+(to-from)/2])
			return
		}
		ranged(w, r)
	}), 4)
	var busy atomic.Int64
	check("a limit of two connections", serve(func(w http.ResponseWriter, r *http.Request, _ int64) {
		defer busy.Add(-1)
		if busy.Add(1) > 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ranged(w, r)
	}), 8)

	// Connections that turn out slow, or send nothing at all, must not hold
	// up the file.
	for name, rate := range map[string]int{"slow connections": 8 << 10, "silent connections": 0} {
		t0 := time.Now()
		check(name, serve(func(w http.ResponseWriter, r *http.Request, n int64) {
			if n != 1 && n != 5 && n != 12 {
				ranged(w, r)
				return
			}
			var from, to int
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			for from <= to && r.Context().Err() == nil {
				end := min(from+rate/10, to+1)
				w.Write(data[from:end])
				w.(http.Flusher).Flush()
				from = end
				time.Sleep(100 * time.Millisecond)
			}
		}), 4)
		if d := time.Since(t0); d > 5*time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}

	// The address behind a redirect is reused, until it expires.
	var hops, direct atomic.Int64
	check("redirect that expires", serve(func(w http.ResponseWriter, r *http.Request, n int64) {
		if r.URL.Path == "/f.mp4" {
			hops.Add(1)
			http.Redirect(w, r, fmt.Sprintf("/signed-%d.mp4", n), http.StatusFound)
			return
		}
		if direct.Add(1) > 6 && r.URL.Path == "/signed-1.mp4" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		ranged(w, r)
	}), 4)
	if h, n := hops.Load(), direct.Load(); h < 2 || h > n/2 {
		t.Errorf("%d redirects for %d requests", h, n)
	}

	var se *StatusError
	_, err := fetchAll(t, serve(func(w http.ResponseWriter, _ *http.Request, _ int64) { w.WriteHeader(http.StatusForbidden) }), 8)
	if !errors.As(err, &se) || se.Code != 403 {
		t.Errorf("refused file: got %v", err)
	}
}

func TestDownloadSegments(t *testing.T) {
	key, iv := []byte("0123456789abcdef"), [16]byte{15: 3}
	var mu sync.Mutex
	failed := make(map[string]bool)
	seg := func(i int) []byte { return bytes.Repeat([]byte{byte(i)}, 1000+i) }
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/key" {
			w.Write(key)
			return
		}
		mu.Lock()
		first := !failed[r.URL.Path]
		failed[r.URL.Path] = true
		mu.Unlock()
		var i int
		fmt.Sscanf(r.URL.Path, "/%d.ts", &i)
		if first && i%5 == 0 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		time.Sleep(time.Duration(rand.Intn(5)) * time.Millisecond) // finish out of order
		b := seg(i)
		if i == 3 {
			pad := aes.BlockSize - len(b)%aes.BlockSize
			b = append(b, bytes.Repeat([]byte{byte(pad)}, pad)...)
			block, _ := aes.NewCipher(key)
			cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(b, b)
		}
		w.Write(b)
	}))
	defer s.Close()

	f := Format{Ext: "ts"}
	var want []byte
	for i := range 40 {
		x := Segment{URL: fmt.Sprintf("%s/%d.ts", s.URL, i), Duration: 1}
		if i == 3 {
			x.key = &segmentKey{url: s.URL + "/key", iv: iv}
		}
		f.Segments = append(f.Segments, x)
		want = append(want, seg(i)...)
	}
	path := filepath.Join(t.TempDir(), "out")
	var tee []byte
	_, err := NewClient(6).Download(context.Background(), []Job{{Format: f, Path: path, Segment: func(b []byte) error {
		tee = append(tee, b...)
		return nil
	}}}, nil)
	got, _ := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) || !bytes.Equal(tee, want) {
		t.Errorf("got %d bytes, want %d, %v", len(got), len(want), err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewClient(6).Download(ctx, []Job{{Format: f, Path: path}}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: got %v", err)
	}
	f.Segments = append(f.Segments, Segment{URL: "http://127.0.0.1:1/x"})
	f.Segments[1].URL = s.URL + "/gone\x7f"
	if _, err := NewClient(6).Download(context.Background(), []Job{{Format: f, Path: path}}, nil); err == nil {
		t.Error("a bad segment must fail the download")
	}
}

// A request that hangs gets company instead of stopping the stream.
func TestStuckSegment(t *testing.T) {
	var asked atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/7.ts" && asked.Add(1) == 1 {
			w.Write([]byte("sta"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, "start of ", r.URL.Path)
	}))
	defer s.Close()
	var f Format
	var want string
	for i := range 30 {
		f.Segments = append(f.Segments, Segment{URL: fmt.Sprintf("%s/%d.ts", s.URL, i), Duration: 1})
		want += fmt.Sprintf("start of /%d.ts", i)
	}
	t0 := time.Now()
	got, err := fetchAll(t, f, 4)
	if err != nil || string(got) != want || time.Since(t0) > 5*time.Second {
		t.Errorf("got %d bytes, want %d, %v after %v", len(got), len(want), err, time.Since(t0))
	}
}

func TestJoinRanges(t *testing.T) {
	got := joinRanges([]Segment{{URL: "a", Off: 0, Len: 10}, {URL: "a", Off: 10, Len: 10, Duration: 1}, {URL: "a", Off: 30, Len: 5}, {URL: "b", Off: 35, Len: 5}, {URL: "c"}, {URL: "c"}})
	if len(got) != 5 || got[0].Len != 20 || got[0].Duration != 1 {
		t.Errorf("got %+v", got)
	}
}
