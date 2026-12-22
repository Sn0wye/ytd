// Package media remuxes audio and video streams into a single file without
// re-encoding and without ffmpeg. It reads MP4 (fragmented or progressive),
// WebM and MPEG-TS/ADTS (HLS segments) inputs and writes progressive
// MP4/M4A, Matroska/WebM and Ogg Opus.
package media

import (
	"fmt"
	"io"
	"math"
	"slices"
)

// Kind is the type of a track.
type Kind int

const (
	Video Kind = iota
	Audio
)

// Sample is one coded frame stored in the source file.
type Sample struct {
	Offset  int64  // position in the source
	Size    uint32 // bytes
	DTS     int64  // decode timestamp, in track timescale
	CTO     int32  // composition offset: PTS = DTS + CTO
	Dur     uint32 // in track timescale
	Key     bool   // sync sample / keyframe
	Discard int64  // Matroska DiscardPadding in ns (Opus end trimming)
}

// Track is a demuxed elementary stream.
type Track struct {
	Kind      Kind
	Codec     string // h264, hevc, av1, vp9, aac, ac3, eac3, opus
	Timescale uint32 // ticks per second
	Samples   []Sample
	Src       io.ReaderAt

	// MediaTime is the edit-list start (in timescale units): the PTS that
	// should be presented at time zero. Non-zero for H.264 with B-frames.
	MediaTime int64
	// Start is how long after the file starts the track does, in timescale
	// units. Set by Align.
	Start int64

	// stsd is the raw MP4 sample description box (MP4 sources only).
	stsd []byte
	// CodecPrivate is the codec configuration in Matroska form: avcC or
	// av1C payload, AAC AudioSpecificConfig or OpusHead.
	CodecPrivate []byte
	// colour is the raw Matroska Colour element (WebM sources only).
	colour []byte

	Width, Height int
	SampleRate    float64
	Channels      int
	CodecDelay    uint64 // ns
	SeekPreRoll   uint64 // ns
	// defaultDuration is the source's Matroska DefaultDuration in ns.
	defaultDuration uint64
}

// Duration returns the track duration in timescale units.
func (t *Track) Duration() int64 {
	if len(t.Samples) == 0 {
		return 0
	}
	last := t.Samples[len(t.Samples)-1]
	return last.DTS + int64(last.Dur) - t.Samples[0].DTS
}

// presentationEnd returns the end of the last presented frame, relative to
// the presentation start, in timescale units.
func (t *Track) presentationEnd() int64 {
	var end int64
	for _, s := range t.Samples {
		end = max(end, s.DTS+int64(s.CTO)+int64(s.Dur))
	}
	return max(end-t.MediaTime, 0)
}

// Seconds converts a timescale value to seconds.
func (t *Track) Seconds(v int64) float64 { return float64(v) / float64(t.Timescale) }

// ptsNS returns the presentation time of sample i in nanoseconds, relative
// to the presentation start.
func (t *Track) ptsNS(i int) int64 {
	s := t.Samples[i]
	return scale(s.DTS+int64(s.CTO)-t.MediaTime+t.Start, 1e9, int64(t.Timescale))
}

func scale(v, num, den int64) int64 {
	// v*num/den without overflow for realistic media durations.
	return v/den*num + v%den*num/den
}

// Containers that Mux can write.
var Containers = []string{"mp4", "mkv", "webm", "m4a", "opus"}

// Supports reports whether container can hold a stream with the given
// codec coming from a source file with extension ext, without re-encoding.
func Supports(container, codec, ext string) bool {
	switch container {
	case "mp4":
		// MP4 output copies the sample descriptions of MP4 sources.
		return ext != "webm" && slices.Contains([]string{"h264", "hevc", "av1", "aac", "ac3", "eac3"}, codec)
	case "m4a":
		return ext == "m4a" && codec == "aac"
	case "webm":
		return slices.Contains([]string{"vp9", "av1", "opus"}, codec)
	case "mkv":
		return slices.Contains([]string{"h264", "hevc", "vp9", "av1", "aac", "ac3", "eac3", "opus"}, codec)
	case "opus":
		return codec == "opus"
	}
	return false
}

// Fits reports whether container can hold the track without re-encoding.
func (t *Track) Fits(container string) bool {
	ext := "m4a"
	if t.stsd == nil {
		ext = "webm"
	}
	return Supports(container, t.Codec, ext)
}

// maxStartGap is how far apart the starts of tracks that belong together can
// be. Beyond it their clocks are unrelated.
const maxStartGap = 10 // seconds

// Align shifts the timelines of tracks that do not start at zero (HLS
// segments carry the broadcast clock, for instance) so that the earliest one
// does, and keeps the others' delay relative to it. YouTube's streams all
// start at zero and do not need it.
func Align(tracks []*Track) {
	starts := make([]float64, len(tracks))
	first, last := math.Inf(1), math.Inf(-1)
	for i, t := range tracks {
		// Frames before MediaTime are decoded but not shown, so they do not
		// count as the start.
		starts[i] = max(t.Seconds(t.firstPTS()-t.MediaTime), 0)
		first, last = min(first, starts[i]), max(last, starts[i])
	}
	for i, t := range tracks {
		base := first
		if last-first > maxStartGap {
			base = starts[i]
		}
		d0, pts0 := t.Samples[0].DTS, t.firstPTS()
		zero := t.MediaTime + int64(math.Round(base*float64(t.Timescale))) - d0 // the PTS shown at time zero
		pts0 -= d0
		for j := range t.Samples {
			t.Samples[j].DTS -= d0
		}
		t.MediaTime, t.Start = zero, 0
		if zero < pts0 {
			t.MediaTime, t.Start = pts0, pts0-zero
		}
	}
}

// firstPTS returns the earliest presentation time. Reordering is limited to
// a few frames, so only the first ones are looked at.
func (t *Track) firstPTS() int64 {
	first := int64(math.MaxInt64)
	for _, s := range t.Samples[:min(len(t.Samples), 64)] {
		first = min(first, s.DTS+int64(s.CTO))
	}
	return first
}

// OpenAll demuxes every audio and video track of a downloaded MP4 or WebM.
func OpenAll(r io.ReaderAt, size int64, ext string) ([]*Track, error) {
	switch ext {
	case "mp4", "m4a", "m4v", "mov":
		return openMP4Tracks(r, size)
	}
	t, err := Open(r, size, ext)
	if err != nil {
		return nil, err
	}
	return []*Track{t}, nil
}

// Open demuxes a downloaded stream. ext is the source extension (mp4, m4a or webm).
func Open(r io.ReaderAt, size int64, ext string) (*Track, error) {
	switch ext {
	case "mp4", "m4a":
		return openMP4(r, size)
	case "webm":
		return openWebM(r, size)
	}
	return nil, fmt.Errorf("unsupported source format %q", ext)
}
