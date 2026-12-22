package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Sn0wye/ytd/pkg/downloader"
	"github.com/Sn0wye/ytd/pkg/generic"
	"github.com/Sn0wye/ytd/pkg/ui"
	"github.com/Sn0wye/ytd/pkg/utils"
	"github.com/Sn0wye/ytd/pkg/youtube"
)

// isOtherSite reports whether input is an address outside YouTube.
func isOtherSite(input string) bool {
	input = strings.TrimSpace(input)
	return generic.IsURL(input) && !generic.IsYouTube(hostOf(input))
}

func hostOf(input string) string {
	if !strings.Contains(input, "://") {
		input = "https://" + input
	}
	u, err := url.Parse(input)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Hostname(), "www.")
}

// downloadGeneric downloads the media found at any address.
func downloadGeneric(input string) error {
	start := time.Now()
	input = strings.TrimSpace(input)
	if itags != "" {
		return errors.New("--itag only applies to YouTube; pick from the list or use --best")
	}
	container, err := resolveContainer()
	if err != nil {
		return err
	}
	if !downloader.HasFormat(format, fileName) && !forceH264 {
		container = "" // decided by what is found
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := generic.NewClient(connections)
	out.Intro(version)
	stopTask := out.Task("Looking for media", "Media found")
	page, err := client.Find(ctx, input)
	stopTask(err)
	if err != nil {
		return err
	}
	if len(page.Entries) > 1 {
		return downloadEntries(ctx, client, page, input, container, start)
	}
	if items != "" || noPlaylistDir {
		return errors.New("--items and --no-playlist-dir only apply to playlists, feeds and pages with several videos")
	}

	e := page.Entries[0]
	m, err := client.Media(ctx, e)
	if err != nil {
		return err
	}
	if m.YouTube != "" {
		return downloadVideo(ctx, m.YouTube, orDefault(container))
	}
	detail := hostOf(input)
	if m.Author != "" {
		detail = m.Author + " · " + detail
	}
	if m.Duration > 0 {
		detail += " · " + ui.Clock(m.Duration)
	}
	out.Describe(m.Title, detail)

	if container == "" {
		container = downloader.GenericContainer(m, audioOnly)
	}
	opts := options(container, outputDir)
	choice, err := chooseGeneric(m, opts)
	if err != nil {
		return err
	}
	output, err := downloader.Generic(ctx, client, m, choice, opts, &trailReporter{container: container})
	if err != nil {
		return err
	}
	saved(output, start)
	return nil
}

// orDefault is the container for YouTube videos when none was asked for.
func orDefault(container string) string {
	switch {
	case container != "":
		return container
	case audioOnly:
		return "m4a"
	}
	return "mp4"
}

// chooseGeneric asks for the quality when there is a choice to make.
func chooseGeneric(m *generic.Media, opts downloader.Options) (downloader.Choice, error) {
	best, err := downloader.GenericBest(m, opts)
	if err != nil {
		return best, err
	}
	if !best.Main.HasVideo {
		best.Main, err = pickGeneric("Audio quality", downloader.GenericAudios(m, nil, opts), genericAudioHeader, genericAudioRow)
		return best, err
	}
	if opts.AudioOnly() {
		out.Picked("Audio quality", "taken from the video")
		return best, nil
	}
	_, videos := downloader.GenericVideos(m, opts)
	if best.Main, err = pickGeneric("Video quality", videos, genericVideoHeader, genericVideoRow); err != nil || best.Main.HasAudio {
		best.Audio = nil
		return best, err
	}
	best.Audio = nil
	if audios := downloader.GenericAudios(m, &best.Main, opts); len(audios) > 0 {
		a, err := pickGeneric("Audio quality", audios, genericAudioHeader, genericAudioRow)
		if err != nil {
			return best, err
		}
		best.Audio = &a
	}
	return best, nil
}

func pickGeneric(label string, list []generic.Format, header string, row func(generic.Format) string) (generic.Format, error) {
	if pickBest || len(list) == 1 {
		out.Picked(label, row(list[0]))
		return list[0], nil
	}
	rows := make([]string, len(list))
	for i, f := range list {
		rows[i] = row(f)
	}
	i, err := out.Select(label, "", header, rows)
	if err != nil {
		return generic.Format{}, err
	}
	return list[i], nil
}

var (
	genericVideoHeader = fmt.Sprintf("%-14s %-6s %10s %10s", "QUALITY", "CODEC", "BITRATE", "SIZE")
	genericAudioHeader = fmt.Sprintf("%-6s %10s %10s  %s", "CODEC", "BITRATE", "SIZE", "LANGUAGE")
)

func genericVideoRow(f generic.Format) string {
	return fmt.Sprintf("%-14s %-6s %10s %10s", f.Resolution(), codecName(f.VideoCodec, f), kbps(f.Bitrate), sizeOf(f))
}

func genericAudioRow(f generic.Format) string {
	return fmt.Sprintf("%-6s %10s %10s  %s", codecName(f.AudioCodec, f), kbps(f.Bitrate), sizeOf(f), f.Language)
}

// codecName falls back to the file type when the page does not tell the codec.
func codecName(codec string, f generic.Format) string {
	if codec == "" {
		return f.Ext
	}
	return youtube.Format{Codec: codec}.CodecLabel()
}

func kbps(bps int) string {
	if bps <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d kbps", bps/1000)
}

// sizeOf marks the size of segmented streams as the estimate it is.
func sizeOf(f generic.Format) string {
	switch {
	case f.Size <= 0:
		return "-"
	case f.File == "":
		return "~" + utils.FormatSize(f.Size)
	}
	return utils.FormatSize(f.Size)
}

// downloadEntries downloads several entries of a feed or page, each with the
// best quality.
func downloadEntries(ctx context.Context, client *generic.Client, page *generic.Page, input, container string, start time.Time) error {
	if fileName != "" {
		return fmt.Errorf("--filename cannot be used here: there are %d videos at this address", len(page.Entries))
	}
	title := page.Title
	if title == "" {
		title = hostOf(input)
	}
	positions, err := downloader.ParseItems(items, len(page.Entries))
	if err != nil {
		return err
	}
	out.Describe(title, fmt.Sprintf("%d of %d entries · %s", len(positions), len(page.Entries), hostOf(input)))
	if items == "" && !pickBest && out.CanPrompt() {
		positions, err = pickEntries(page.Entries, func(e *generic.Entry) (string, time.Duration) { return entryTitle(e), e.Duration })
		if err != nil {
			return err
		}
	}

	opts := options("", outputDir)
	if !noPlaylistDir {
		opts.OutputDir = filepath.Join(outputDir, downloader.Name("", title, "media"))
	}
	as := container
	if as == "" {
		as = "found"
	}
	out.Picked("Saving as "+as, "best quality · "+ui.ShortPath(opts.OutputDir))

	yt := youtube.NewClient(connections)
	queue := make([]queued, len(positions))
	for i, pos := range positions {
		e := page.Entries[pos-1]
		var m *generic.Media
		queue[i] = queued{title: entryTitle(e), id: e.YouTube, container: container,
			prepare: func(q *queued) (err error) {
				if m, err = client.Media(ctx, e); err != nil {
					return err
				}
				if m.YouTube == "" {
					if q.container == "" {
						q.container = downloader.GenericContainer(m, audioOnly)
					}
					return nil
				}
				q.container = orDefault(q.container)
				v, err := yt.GetVideo(ctx, m.YouTube)
				if err == nil {
					q.title = v.Title // what the file will be called
				}
				return err
			},
			fetch: func(o downloader.Options, r downloader.Reporter) (string, error) {
				if m.YouTube != "" {
					return downloader.FetchBest(ctx, yt, m.YouTube, o, r)
				}
				choice, err := downloader.GenericBest(m, o)
				if err != nil {
					return "", err
				}
				return downloader.Generic(ctx, client, m, choice, o, r)
			}}
	}
	return downloadAll(ctx, queue, opts, start)
}

func entryTitle(e *generic.Entry) string {
	if e.Title == "" && e.YouTube != "" {
		return "YouTube video " + e.YouTube
	}
	return e.Title
}
