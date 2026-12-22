package downloader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Sn0wye/ytd/pkg/ffmpeg"
	"github.com/Sn0wye/ytd/pkg/generic"
	"github.com/Sn0wye/ytd/pkg/media"
)

// Choice is what to download from a generic.Media: a format, plus its audio
// when that is a separate download.
type Choice struct {
	Main  generic.Format
	Audio *generic.Format
}

func (c Choice) formats() []generic.Format {
	if c.Audio == nil {
		return []generic.Format{c.Main}
	}
	return []generic.Format{c.Main, *c.Audio}
}

// asIs reports whether the choice is a plain file that already is what o
// asks for, so it can be saved without touching it.
func (c Choice) asIs(o Options) bool {
	f := c.Main
	if f.File == "" || c.Audio != nil || o.ForceH264 || (f.HasVideo && o.AudioOnly()) {
		return false
	}
	return o.Container == f.Ext || (o.Container == "mp4" && f.Ext == "m4v")
}

// GenericContainer picks the output format when the user did not ask for
// one: plain files stay what they are, and streams become mp4 (m4a for
// audio) if their codecs fit, or else mkv (opus).
func GenericContainer(m *generic.Media, audioOnly bool) string {
	videos, audios := m.VideoFormats(), m.AudioFormats()
	fit := func(list []generic.Format, container string) bool {
		return slices.ContainsFunc(list, func(f generic.Format) bool { return genericFits(f, container) })
	}
	if audioOnly || len(videos) == 0 {
		switch {
		case len(audios) > 0 && audios[0].File != "" && audios[0].Segments == nil && len(videos) == 0:
			return audios[0].Ext
		case len(audios) > 0 && !fit(audios, "m4a") && fit(audios, "opus"):
			return "opus"
		}
		return "m4a"
	}
	best := videos[0]
	if best.File != "" && !m.Split(best) {
		return best.Ext
	}
	if !fit(videos, "mp4") || (m.Split(best) && !fit(m.AudioFor(best), "mp4")) {
		return "mkv"
	}
	return "mp4"
}

// genericFits reports whether f can go into container without re-encoding,
// as far as the page or manifest tells. Unknown codecs get the benefit of
// the doubt: Generic checks again once it has the data.
func genericFits(f generic.Format, container string) bool {
	ext := f.Ext
	if ext != "webm" {
		ext = "m4a" // MP4 and MPEG-TS sources can go into the same containers
	}
	for _, codec := range []string{f.VideoCodec, f.AudioCodec} {
		if codec != "" && codec != "mp3" && !media.Supports(container, codec, ext) {
			return false
		}
	}
	if f.VideoCodec == "" && f.AudioCodec == "" && f.Ext == "webm" {
		return container != "mp4" && container != "m4a"
	}
	return true
}

// GenericVideos returns the formats with video, and those that fit o.
func GenericVideos(m *generic.Media, o Options) (all, usable []generic.Format) {
	all = m.VideoFormats()
	if o.transcodes() {
		return all, all
	}
	for _, f := range all {
		if genericFits(f, o.Container) {
			usable = append(usable, f)
		}
	}
	return all, usable
}

// GenericAudios returns the audio formats that go with v and fit o, or, for
// audio-only output, every one that does. When nothing fits, ffmpeg can
// convert them, so all are returned.
func GenericAudios(m *generic.Media, v *generic.Format, o Options) []generic.Format {
	list := m.AudioFormats()
	if v != nil {
		list = m.AudioFor(*v)
	}
	var usable []generic.Format
	for _, f := range list {
		if o.Container != "mp3" && genericFits(f, o.Container) {
			usable = append(usable, f)
		}
	}
	if len(usable) == 0 {
		return list
	}
	return usable
}

// GenericBest picks the best formats for o without prompting.
func GenericBest(m *generic.Media, o Options) (Choice, error) {
	all, usable := GenericVideos(m, o)
	audios := GenericAudios(m, nil, o)
	if len(audios) > 0 && (o.AudioOnly() || (len(all) == 0 && audios[0].Ext == o.Container)) {
		return Choice{Main: audios[0]}, nil
	}
	if o.AudioOnly() {
		// Take the sound of the smallest video that has it.
		slices.Reverse(all)
		for _, f := range all {
			if f.HasAudio {
				return Choice{Main: f}, nil
			}
		}
		return Choice{}, errors.New("there is no audio to download")
	}
	if len(all) == 0 {
		return Choice{}, fmt.Errorf("there is only audio here, which cannot be saved as %s; use --audio-only", o.Container)
	}
	if len(usable) == 0 {
		return Choice{}, fmt.Errorf("no video streams can be saved as %s; try --format mkv", o.Container)
	}
	c := Choice{Main: usable[0]}
	if audios := GenericAudios(m, &c.Main, o); !c.Main.HasAudio && len(audios) > 0 {
		c.Audio = &audios[0]
	}
	return c, nil
}

// Generic downloads ch and writes the output file, returning its path. It
// copies the streams when they fit the container and needs ffmpeg only for
// what the media package cannot read or the container cannot hold.
func Generic(ctx context.Context, c *generic.Client, m *generic.Media, ch Choice, o Options, r Reporter) (string, error) {
	if err := os.MkdirAll(o.OutputDir, 0o755); err != nil {
		return "", err
	}

	if ch.asIs(o) {
		// Straight into the output directory: moving a file there from
		// another disk would copy it once more.
		part, err := os.CreateTemp(o.OutputDir, ".ytd-*.part")
		if err != nil {
			return "", err
		}
		part.Close()
		defer os.Remove(part.Name())
		r.Begin(StageDownload)
		_, err = c.Download(ctx, []generic.Job{{Format: ch.Main, Path: part.Name()}}, r.Bytes)
		r.End(StageDownload, err)
		if err != nil {
			return "", err
		}
		if err := os.Chmod(part.Name(), 0o644); err != nil {
			return "", err
		}
		output := OutputPath(o.OutputDir, o.FileName, m.Title, "media", o.Container)
		return output, os.Rename(part.Name(), output)
	}
	if o.transcodes() {
		if err := ffmpeg.CheckInstalled(); err != nil {
			return "", fmt.Errorf("%s output needs ffmpeg to re-encode: %w", o.Container, err)
		}
	}

	if o.TmpDir != "" {
		if err := os.MkdirAll(o.TmpDir, 0o755); err != nil {
			return "", err
		}
	}
	workDir, err := os.MkdirTemp(o.TmpDir, "ytd-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)

	formats := ch.formats()
	jobs := make([]generic.Job, len(formats))
	demux := make([]*media.SegmentDemuxer, len(formats))
	demuxErr := make([]error, len(formats))
	for i, f := range formats {
		jobs[i] = generic.Job{Format: f, Path: filepath.Join(workDir, fmt.Sprintf("%d.%s", i, f.Ext))}
		if f.HLS == "" {
			continue
		}
		// HLS segments are demuxed while the rest downloads. The raw stream
		// is kept too, in case it turns out to need ffmpeg or to be MP4.
		demux[i] = media.NewSegmentDemuxer(workDir)
		defer demux[i].Close()
		jobs[i].Segment = func(b []byte) error {
			if demuxErr[i] == nil {
				demuxErr[i] = demux[i].Write(b)
			}
			return nil
		}
	}
	r.Begin(StageDownload)
	results, err := c.Download(ctx, jobs, r.Bytes)
	r.End(StageDownload, err)
	if err != nil {
		return "", err
	}

	output := OutputPath(o.OutputDir, o.FileName, m.Title, "media", o.Container)
	meta := media.Meta{Title: m.Title, Artist: m.Author}
	if !o.transcodes() {
		var tracks []*media.Track
		var err error
		for i := range jobs {
			var list []*media.Track
			if demux[i] != nil && results[i].Ext == "ts" {
				if err = demuxErr[i]; err == nil {
					list, err = demux[i].Tracks()
				}
			} else {
				var closeFile func() error
				if list, closeFile, err = openMedia(jobs[i].Path, results[i].Ext); err == nil {
					defer closeFile()
				}
			}
			if err != nil {
				break
			}
			tracks = append(tracks, list...)
		}
		if err == nil {
			tracks = keep(tracks, ch, o)
			if muxable(tracks, o) {
				for i, r := range results {
					if demux[i] != nil && r.Ext == "ts" {
						os.Remove(jobs[i].Path) // free the space, the demuxer has the frames
					}
				}
				media.Align(tracks)
				r.Begin(StageMux)
				err := media.MuxTracks(output, o.Container, tracks, meta)
				r.End(StageMux, err)
				if err != nil {
					return "", fmt.Errorf("writing %s: %w", o.Container, err)
				}
				return output, nil
			}
		}
	}

	if err := ffmpeg.CheckInstalled(); err != nil {
		return "", fmt.Errorf("saving this stream as %s needs ffmpeg: %w", o.Container, err)
	}
	job := ffmpeg.Job{
		Container: o.Container, ForceH264: o.ForceH264, Title: meta.Title, Artist: meta.Artist, Output: output,
		VideoBitrate: float64(ch.Main.Bitrate) / 1000,
		Progress:     func(done time.Duration) { r.Media(done, m.Duration) },
	}
	for i := range jobs {
		video, audio, err := ffmpeg.Probe(ctx, jobs[i].Path)
		if err != nil {
			return "", err
		}
		if video != "" && job.VideoPath == "" && !o.AudioOnly() {
			job.VideoPath, job.VideoCodec = jobs[i].Path, video
		}
		if audio != "" && (job.AudioPath == "" || i > 0) {
			job.AudioPath, job.AudioCodec = jobs[i].Path, audio
		}
	}
	r.Begin(StageTranscode)
	err = ffmpeg.Run(ctx, job)
	r.End(StageTranscode, err)
	if err != nil {
		os.Remove(output)
		return "", err
	}
	return output, nil
}

func openMedia(path, ext string) ([]*media.Track, func() error, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil {
		var list []*media.Track
		if list, err = media.OpenAll(f, st.Size(), ext); err == nil {
			return list, f.Close, nil
		}
	}
	f.Close()
	return nil, nil, err
}

// keep picks the first video track and the audio track for the output: the
// separately chosen one, if any, over one that came along with the video.
func keep(tracks []*media.Track, ch Choice, o Options) []*media.Track {
	var video, audio *media.Track
	for _, t := range tracks {
		switch {
		case t.Kind == media.Video && video == nil:
			video = t
		case t.Kind == media.Audio && (audio == nil || ch.Audio != nil):
			audio = t
		}
	}
	var out []*media.Track
	if video != nil && !o.AudioOnly() {
		out = append(out, video)
	}
	if audio != nil {
		out = append(out, audio)
	}
	return out
}

// muxable reports whether the media package can write tracks as o asks.
func muxable(tracks []*media.Track, o Options) bool {
	if len(tracks) == 0 || (!o.AudioOnly() && tracks[0].Kind != media.Video) {
		return false
	}
	for _, t := range tracks {
		if !t.Fits(o.Container) {
			return false
		}
	}
	return true
}
