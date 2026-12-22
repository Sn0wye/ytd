package downloader

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sn0wye/ytd/pkg/generic"
)

// genericSite serves the test data of the media package, and an HLS stream
// of it with everything in one segment.
func genericSite(t *testing.T) *httptest.Server {
	t.Helper()
	files := http.FileServer(http.Dir("../media/testdata"))
	playlist := func(segment string) string {
		return "#EXTM3U\n#EXTINF:2,\n" + segment + "\n#EXT-X-ENDLIST\n"
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			w.Write([]byte("#EXTM3U\n" +
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"English\",DEFAULT=YES,URI=\"aac.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=100000,RESOLUTION=64x64,CODECS=\"avc1.64000a,mp4a.40.2\",AUDIO=\"a\"\nts.m3u8\n"))
		case "/ts.m3u8":
			w.Write([]byte(playlist("av.ts")))
		case "/aac.m3u8":
			w.Write([]byte(playlist("audio.aac")))
		case "/fmp4.m3u8":
			w.Write([]byte(strings.Replace(playlist("av-frag.mp4"), "#EXTINF", "#EXT-X-MAP:URI=\"av-frag.mp4\",BYTERANGE=\"0@0\"\n#EXTINF", 1)))
		default:
			files.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestGeneric(t *testing.T) {
	s := genericSite(t)
	cases := []struct {
		name, path, container string // container "" lets GenericContainer decide
		audioOnly             bool
		want                  string // extension and codecs of the output
	}{
		{"file as it is", "/av.mp4", "", false, "mp4 h264 aac"},
		{"webm as it is", "/video.webm", "", false, "webm vp9"},
		{"audio file as it is", "/audio.m4a", "", false, "m4a aac"},
		{"remuxed file", "/av.mp4", "mkv", false, "mkv h264 aac"},
		{"sound of a video file", "/av.mp4", "", true, "m4a aac"},
		{"HLS", "/ts.m3u8", "", false, "mp4 h264 aac"},
		{"HLS to mkv", "/ts.m3u8", "mkv", false, "mkv h264 aac"},
		{"HLS with separate audio", "/master.m3u8", "", false, "mp4 h264 aac"},
		{"HLS audio only", "/master.m3u8", "", true, "m4a aac"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			client := generic.NewClient(4)
			page, err := client.Find(ctx, s.URL+c.path)
			if err != nil {
				t.Fatal(err)
			}
			m, err := client.Media(ctx, page.Entries[0])
			if err != nil {
				t.Fatal(err)
			}
			container := c.container
			if container == "" {
				container = GenericContainer(m, c.audioOnly)
			}
			o := Options{OutputDir: t.TempDir(), TmpDir: t.TempDir(), Container: container}
			choice, err := GenericBest(m, o)
			if err != nil {
				t.Fatal(err)
			}
			path, err := Generic(ctx, client, m, choice, o, nopReporter{})
			if err != nil {
				t.Fatal(err)
			}
			got := strings.TrimPrefix(filepath.Ext(path), ".")
			if got == "mkv" {
				// Only written, never read, by the media package.
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for id, codec := range map[string]string{"V_MPEG4/ISO/AVC": "h264", "A_AAC": "aac"} {
					if !bytes.Contains(b, []byte(id)) {
						t.Errorf("no %s track", codec)
					}
				}
				got = "mkv h264 aac"
			} else {
				tracks, closeFile, err := openMedia(path, got)
				if err != nil {
					t.Fatal(err)
				}
				defer closeFile()
				for _, tr := range tracks {
					got += " " + tr.Codec
				}
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
			// Nothing else may stay behind.
			for _, dir := range []string{o.OutputDir, o.TmpDir} {
				list, _ := os.ReadDir(dir)
				if want := map[string]int{o.OutputDir: 1, o.TmpDir: 0}[dir]; len(list) != want {
					t.Errorf("%d files in %s, want %d", len(list), dir, want)
				}
			}
		})
	}
}

func TestGenericChoices(t *testing.T) {
	video := func(codec, ext string, height int, audio bool) generic.Format {
		return generic.Format{HasVideo: true, HasAudio: audio, VideoCodec: codec, Ext: ext, Height: height, File: "x"}
	}
	opus := generic.Format{HasAudio: true, AudioCodec: "opus", Ext: "webm", File: "x"}
	aac := generic.Format{HasAudio: true, AudioCodec: "aac", Ext: "mp4", File: "x"}

	vp9 := &generic.Media{Formats: []generic.Format{video("vp9", "webm", 1080, false), opus}}
	if got := GenericContainer(vp9, false); got != "mp4" && got != "mkv" {
		t.Errorf("VP9 with Opus goes into %s", got)
	}
	if got := GenericContainer(vp9, true); got != "opus" && got != "webm" {
		t.Errorf("Opus goes into %s", got)
	}
	both := &generic.Media{Formats: []generic.Format{video("vp9", "webm", 1080, false), video("h264", "mp4", 720, false), aac, opus}}
	for container, want := range map[string]string{"webm": "vp9 opus", "mkv": "vp9"} {
		c, err := GenericBest(both, Options{Container: container})
		if err != nil || c.Audio == nil || !strings.HasPrefix(c.Main.VideoCodec+" "+c.Audio.AudioCodec, want) {
			t.Errorf("%s: got %+v, %v", container, c, err)
		}
	}
	silent := &generic.Media{Formats: []generic.Format{video("h264", "mp4", 720, false)}}
	if _, err := GenericBest(silent, Options{Container: "m4a"}); err == nil {
		t.Error("audio of a silent video should fail")
	}
	if _, err := GenericBest(&generic.Media{Formats: []generic.Format{aac}}, Options{Container: "mkv"}); err == nil {
		t.Error("video container for audio should fail")
	}
}

type nopReporter struct{ Reporter }

func (nopReporter) Begin(Stage)        {}
func (nopReporter) End(Stage, error)   {}
func (nopReporter) Bytes(int64, int64) {}
