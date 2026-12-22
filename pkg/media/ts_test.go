package media

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// demux feeds segments to a SegmentDemuxer and returns its tracks.
func demux(t *testing.T, segments ...[]byte) []*Track {
	t.Helper()
	d := NewSegmentDemuxer(t.TempDir())
	t.Cleanup(d.Close)
	for _, s := range segments {
		if err := d.Write(s); err != nil {
			t.Fatal(err)
		}
	}
	tracks, err := d.Tracks()
	if err != nil {
		t.Fatal(err)
	}
	return tracks
}

// split cuts a transport stream into n segments at packet boundaries.
func split(b []byte, n int) (out [][]byte) {
	size := len(b) / tsPacket / n * tsPacket
	for range n - 1 {
		out, b = append(out, b[:size]), b[size:]
	}
	return append(out, b)
}

func TestSegmentDemuxer(t *testing.T) {
	tracks := demux(t, split(readTestdata(t, "av.ts"), 3)...)
	if len(tracks) != 2 {
		t.Fatalf("got %d tracks, want 2", len(tracks))
	}
	v, a := tracks[0], tracks[1]
	if v.Codec != "h264" || v.Width != 64 || v.Height != 64 || len(v.Samples) != 60 || !v.Samples[0].Key {
		t.Errorf("video: %s %dx%d, %d frames, first key %v", v.Codec, v.Width, v.Height, len(v.Samples), v.Samples[0].Key)
	}
	keys := 0
	for _, s := range v.Samples {
		if s.Key {
			keys++
		}
		if s.Dur != 3000 {
			t.Errorf("frame lasts %d ticks, want 3000", s.Dur)
			break
		}
	}
	if keys != 2 {
		t.Errorf("got %d keyframes, want 2", keys)
	}
	if a.Codec != "aac" || a.SampleRate != 44100 || a.Channels != 1 {
		t.Errorf("audio: %s %v Hz %d ch", a.Codec, a.SampleRate, a.Channels)
	}
	if secs := a.Seconds(a.Duration()); secs < 1.95 || secs > 2.1 {
		t.Errorf("audio lasts %.3fs, want ~2s", secs)
	}

	// The clock of a transport stream starts anywhere; the output at zero.
	Align(tracks)
	starts := []int64{v.ptsNS(0), a.ptsNS(0)}
	if min(starts[0], starts[1]) != 0 || max(starts[0], starts[1]) > 1e8 {
		t.Errorf("tracks start at %v ns, want the first at 0 and the other close", starts)
	}
}

// streamMD5 returns the checksum of each coded stream, or skips the test.
func streamMD5(t *testing.T, path string) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", "0", "-c", "copy", "-f", "streamhash", "-hash", "md5", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var hashes []string
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Split(l, ","); len(f) == 3 && !strings.HasPrefix(l, "#") {
			hashes = append(hashes, strings.TrimSpace(f[2]))
		}
	}
	return strings.Join(hashes, " ")
}

// The remuxed frames must be the ones ffmpeg sees in the source.
func TestSegmentsMatchFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	ref := filepath.Join(t.TempDir(), "ref.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-i", "testdata/av.ts", "-map", "0", "-c", "copy", ref).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := streamMD5(t, ref)
	for _, container := range []string{"mp4", "mkv"} {
		tracks := demux(t, readTestdata(t, "av.ts"))
		Align(tracks)
		out := filepath.Join(t.TempDir(), "out."+container)
		if err := MuxTracks(out, container, tracks, Meta{}); err != nil {
			t.Fatal(err)
		}
		if got := streamMD5(t, out); got != want || got == "" {
			t.Errorf("%s: streams differ\n got %s\nwant %s", container, got, want)
		}
		decodeWithFFmpeg(t, out)
	}
}

// Old packagers start PES packets in the middle of a frame.
func TestUnitsNotAlignedToPES(t *testing.T) {
	want := demux(t, readTestdata(t, "av.ts"))[0]
	d := NewSegmentDemuxer(t.TempDir())
	defer d.Close()
	s, err := d.newStream(&Track{Kind: Video, Codec: "h264", Timescale: tsClock})
	if err != nil {
		t.Fatal(err)
	}
	var es []byte
	type unit struct{ start, dts int }
	var units []unit
	for _, x := range want.Samples {
		units = append(units, unit{len(es), int(x.DTS)})
		buf := make([]byte, x.Size)
		if _, err := want.Src.ReadAt(buf, x.Offset); err != nil {
			t.Fatal(err)
		}
		for len(buf) > 0 {
			n := 4 + int(be.Uint32(buf))
			es = append(append(es, 0, 0, 0, 1), buf[4:n]...)
			buf = buf[n:]
		}
	}
	pes := func(b []byte, dts int) []byte {
		ts := func(prefix byte) []byte {
			return []byte{prefix<<4 | byte(dts>>30&7)<<1 | 1, byte(dts >> 22), byte(dts>>15)<<1 | 1, byte(dts >> 7), byte(dts)<<1 | 1}
		}
		return append(append([]byte{0, 0, 1, 0xe0, 0, 0, 0x80, 0x80, 5}, ts(2)...), b...)
	}
	const tail = 35 // bytes of each frame that go into the next packet
	from := 0
	for i, u := range units {
		to := len(es)
		if i+1 < len(units) {
			to = units[i+1].start + tail
		}
		s.pes = append(s.pes[:0], pes(es[from:to], u.dts)...)
		if i > 0 && from <= u.start {
			t.Fatal("bad test: packets are aligned")
		}
		// The timestamp is that of the frame starting inside the packet.
		if i+1 < len(units) && i > 0 {
			s.pes = append(s.pes[:0], pes(es[from:to], units[i+1].dts)...)
		}
		if i == 0 { // holds the start of two frames; the first one's time counts
			s.pes = append(s.pes[:0], pes(es[from:units[1].start-1], u.dts)...)
			if err := d.flushPES(s); err != nil {
				t.Fatal(err)
			}
			s.pes = append(s.pes[:0], pes(es[units[1].start-1:to], units[1].dts)...)
		}
		if err := d.flushPES(s); err != nil {
			t.Fatal(err)
		}
		from = to
	}
	tracks, err := d.Tracks()
	if err != nil {
		t.Fatal(err)
	}
	got := tracks[0]
	if len(got.Samples) != len(want.Samples) {
		t.Fatalf("got %d frames, want %d", len(got.Samples), len(want.Samples))
	}
	for i := range got.Samples {
		if g, w := got.Samples[i], want.Samples[i]; g.Size != w.Size || g.DTS != w.DTS || g.Key != w.Key {
			t.Fatalf("frame %d: got %+v, want %+v", i, g, w)
		}
	}
}

func TestPackedAudio(t *testing.T) {
	adts := readTestdata(t, "audio.aac")
	owner := "com.apple.streaming.transportStreamTimestamp\x00"
	frame := append([]byte("PRIV\x00\x00\x00\x35\x00\x00"+owner), 0, 0, 0, 0, 0, 0x0d, 0xbb, 0xa0) // 900000 ticks
	id3 := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, byte(len(frame))}, frame...)
	tr := demux(t, append(id3, adts...))[0]
	if tr.Codec != "aac" || tr.Samples[0].DTS != 10*44100 {
		t.Errorf("got %s starting at %d, want aac at %d", tr.Codec, tr.Samples[0].DTS, 10*44100)
	}
	if n := len(demux(t, adts)[0].Samples); n != len(tr.Samples) {
		t.Errorf("%d frames without the ID3 tag, %d with it", n, len(tr.Samples))
	}
}

func TestSegmentErrors(t *testing.T) {
	d := NewSegmentDemuxer(t.TempDir())
	defer d.Close()
	if err := d.Write([]byte("<html>not found</html>")); !errors.Is(err, ErrUnsupported) {
		t.Errorf("web page as a segment: got %v", err)
	}
	hevc := bytes.Clone(readTestdata(t, "av.ts"))
	i := bytes.Index(hevc, []byte{0x1b, 0xe1, 0x00}) // H.264 on PID 256 in the PMT
	if i < 0 {
		t.Fatal("no H.264 stream in the program map")
	}
	hevc[i] = 0x24
	if err := NewSegmentDemuxer(t.TempDir()).Write(hevc); !errors.Is(err, ErrUnsupported) {
		t.Errorf("HEVC: got %v, want ErrUnsupported", err)
	}
}

func TestTimeline(t *testing.T) {
	var c tsTimeline
	steps := []struct{ ts, expected, want int64 }{
		{1<<33 - 3000, -1, 1<<33 - 3000},
		{0, 1 << 33, 1 << 33}, // the 33-bit clock wraps
		{3000, 1<<33 + 3000, 1<<33 + 3000},
		{90_000_000, 1<<33 + 6000, 1<<33 + 6000},           // a splice to another clock
		{90_003_000, 1<<33 + 9000, 1<<33 + 9000},           // which then goes on
		{90_002_000, 1<<33 + 9500, 1<<33 + 8000},           // audio follows the same shift
		{90_003_000 + 45000, 1<<33 + 12000, 1<<33 + 54000}, // a short gap is kept
	}
	for i, s := range steps {
		if got := c.at(s.ts, s.expected); got != s.want {
			t.Errorf("step %d: at(%d) = %d, want %d", i, s.ts, got, s.want)
		}
	}
}

func TestSPS(t *testing.T) {
	cases := []struct {
		sps  []byte
		w, h int
	}{
		// 1920x1080: coded as 1088 lines and cropped.
		{[]byte{0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0xc0, 0x44, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc6, 0x58}, 1920, 1080},
	}
	for _, c := range cases {
		i, err := parseSPS(c.sps)
		if err != nil || i.width != c.w || i.height != c.h {
			t.Errorf("got %dx%d, %v; want %dx%d", i.width, i.height, err, c.w, c.h)
		}
	}
	if _, err := parseSPS([]byte{0x67, 0x64}); err == nil {
		t.Error("short SPS should fail")
	}
}

// Progressive and fragmented files with both tracks give the same frames.
func TestMuxedMP4(t *testing.T) {
	var counts [][2]int
	for _, name := range []string{"av.mp4", "av-frag.mp4"} {
		b := readTestdata(t, name)
		tracks, err := OpenAll(bytes.NewReader(b), int64(len(b)), "mp4")
		if err != nil || len(tracks) != 2 {
			t.Fatalf("%s: %d tracks, %v", name, len(tracks), err)
		}
		v, a := tracks[0], tracks[1]
		if v.Codec != "h264" || len(v.Samples) != 60 || !v.Samples[0].Key || v.Samples[1].Key || a.Codec != "aac" {
			t.Errorf("%s: %s with %d frames, %s", name, v.Codec, len(v.Samples), a.Codec)
		}
		counts = append(counts, [2]int{len(v.Samples), len(a.Samples)})
		Align(tracks)
		// Without an edit list, the B-frames of the fragmented file delay the
		// video by two frames. ffprobe reports the same.
		if want := []int64{0, 66666666}[len(counts)-1]; v.ptsNS(0) != want {
			t.Errorf("%s: video starts at %d ns, want %d", name, v.ptsNS(0), want)
		}
		out := filepath.Join(t.TempDir(), "out.mkv")
		if err := MuxTracks(out, "mkv", tracks, Meta{}); err != nil {
			t.Fatal(err)
		}
		if got, want := streamMD5(t, out), streamMD5(t, filepath.Join("testdata", name)); got != want {
			t.Errorf("%s: streams differ\n got %s\nwant %s", name, got, want)
		}
	}
	if counts[0] != counts[1] {
		t.Errorf("progressive has %v frames, fragmented %v", counts[0], counts[1])
	}
}

// A late track is delayed with an edit list instead of losing sync.
func TestStartDelay(t *testing.T) {
	tracks := demux(t, readTestdata(t, "av.ts"))
	for i := range tracks[1].Samples {
		tracks[1].Samples[i].DTS += 44100 / 2
	}
	Align(tracks)
	if d := tracks[1].Seconds(tracks[1].Start); d < 0.4 || d > 0.6 {
		t.Fatalf("audio delayed by %.3fs, want ~0.5s", d)
	}
	out := filepath.Join(t.TempDir(), "out.mp4")
	if err := MuxTracks(out, "mp4", tracks, Meta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "stream=start_time", "-of", "csv=p=0", out).Output()
	if s := strings.TrimSpace(string(b)); err != nil || !(strings.HasPrefix(s, "0.4") || strings.HasPrefix(s, "0.5")) {
		t.Errorf("ffprobe says audio starts at %q, %v", s, err)
	}
}

// Damaged input must end in an error, not a panic.
func FuzzDemux(f *testing.F) {
	for _, n := range []string{"av.ts", "av.mp4", "av-frag.mp4", "audio.aac"} {
		b, err := os.ReadFile(filepath.Join("testdata", n))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b[:min(len(b), 20000)])
	}
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, b []byte) {
		start := time.Now()
		defer func() {
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("took %v", d)
			}
		}()
		if tracks, err := OpenAll(bytes.NewReader(b), int64(len(b)), "mp4"); err == nil {
			Align(tracks)
		}
		d := NewSegmentDemuxer(dir)
		defer d.Close()
		if d.Write(b) == nil {
			if tracks, err := d.Tracks(); err == nil {
				Align(tracks)
			}
		}
	})
}
