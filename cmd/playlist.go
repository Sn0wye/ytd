package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sn0wye/ytd/pkg/downloader"
	"github.com/Sn0wye/ytd/pkg/ffmpeg"
	"github.com/Sn0wye/ytd/pkg/ui"
	"github.com/Sn0wye/ytd/pkg/utils"
	"github.com/Sn0wye/ytd/pkg/youtube"
)

// errSomeFailed ends a playlist run in which some videos failed. The summary
// is already printed, so the command only sets the exit code.
var errSomeFailed = errors.New("some playlist videos failed")

const maxLabel = 60

func downloadPlaylist(listID, container string) error {
	if fileName != "" {
		return errors.New("--filename cannot be used with a playlist (each video is named after its title)")
	}
	if itags != "" {
		return errors.New("--itag cannot be used with a playlist (itags differ per video); the best quality for the format is used")
	}
	start := time.Now()
	opts := options(container, outputDir)
	if container == "mp3" || forceH264 {
		// Fail before listing the playlist rather than on every video.
		if err := ffmpeg.CheckInstalled(); err != nil {
			return fmt.Errorf("%s output needs ffmpeg to re-encode: %w", container, err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := youtube.NewClient(connections)
	out.Intro(version)
	stopTask := out.Task("Fetching playlist", "Playlist found")
	p, err := client.GetPlaylist(ctx, listID)
	stopTask(err)
	if err != nil {
		return err
	}
	positions, err := downloader.ParseItems(items, len(p.Entries))
	if err != nil {
		return err
	}
	detail := fmt.Sprintf("%d videos", len(p.Entries))
	if len(positions) != len(p.Entries) {
		detail = fmt.Sprintf("%d of %d videos", len(positions), len(p.Entries))
	}
	if p.Skipped > 0 {
		detail += fmt.Sprintf(" · %d private or deleted left out", p.Skipped)
	}
	out.Describe(p.Title, detail)

	// Without --items or --best, let the user untick videos in a checklist.
	if items == "" && !pickBest && out.CanPrompt() {
		if positions, err = pickEntries(p.Entries, func(e youtube.Entry) (string, time.Duration) { return e.Title, e.Duration }); err != nil {
			return err
		}
	}

	if !noPlaylistDir {
		opts.OutputDir = filepath.Join(outputDir, downloader.Name("", p.Title, p.ID))
	}
	out.Picked("Saving as "+container, "best quality · "+ui.ShortPath(opts.OutputDir))

	queue := make([]queued, len(positions))
	for i, pos := range positions {
		e := p.Entries[pos-1]
		queue[i] = queued{title: e.Title, id: e.ID, container: container,
			fetch: func(o downloader.Options, r downloader.Reporter) (string, error) {
				return downloader.FetchBest(ctx, client, e.ID, o, r)
			}}
	}
	return downloadAll(ctx, queue, opts, start)
}

// queued is one entry of a playlist or of a page with several videos.
type queued struct {
	title, id string
	container string
	// prepare, if set, runs first and may set the container and title.
	prepare func(q *queued) error
	fetch   func(downloader.Options, downloader.Reporter) (string, error)
}

// downloadAll downloads the queue one by one into opts.OutputDir. Entries
// already there are skipped and one that fails does not stop the others.
func downloadAll(ctx context.Context, queue []queued, opts downloader.Options, start time.Time) error {
	var saved, skipped int
	var failed []string
	dups := make(map[string]int) // videos seen so far per file name
	for k, q := range queue {
		began := time.Now()
		var err error
		if q.prepare != nil {
			err = q.prepare(&q)
		}
		label := fmt.Sprintf("[%d/%d] %s", k+1, len(queue), truncate(q.title, maxLabel))
		name := downloader.Name("", q.title, q.id)
		dup := dups[name]
		dups[name]++

		r := &entryReporter{label: label}
		var path string
		if err == nil && downloader.Exists(opts.OutputDir, name, q.container, dup) {
			out.Picked(label, "already downloaded")
			skipped++
			continue
		}
		if err == nil {
			opts.Container = q.container
			path, err = q.fetch(opts, r)
		}
		if ctx.Err() != nil {
			r.fail(ctx.Err())
			return ui.ErrAborted
		}
		if err != nil {
			r.fail(err)
			out.Warn(err.Error())
			failed = append(failed, strings.TrimSpace(fmt.Sprintf("%s  %s", q.id, q.title)))
			continue
		}
		var size int64
		if st, err := os.Stat(path); err == nil {
			size = st.Size()
		}
		r.bar.Done(label, fmt.Sprintf("%s · %.1fs", utils.FormatSize(size), time.Since(began).Seconds()))
		saved++
	}

	summary := fmt.Sprintf("%d saved, %d skipped, %d failed", saved, skipped, len(failed))
	details := []string{fmt.Sprintf("%s · %s", ui.ShortPath(opts.OutputDir), ui.Duration(time.Since(start)))}
	if len(failed) > 0 {
		details = append(details, "Failed:")
		details = append(details, failed...)
	}
	out.Finish(len(failed) == 0, summary, strings.Join(details, "\n"))
	if len(failed) > 0 {
		return errSomeFailed
	}
	return nil
}

// pickEntries shows the playlist as a checklist with every video selected
// and returns the 1-based positions the user kept.
func pickEntries[E any](entries []E, describe func(E) (string, time.Duration)) ([]int, error) {
	w := len(strconv.Itoa(len(entries)))
	rows := make([]string, len(entries))
	for i, e := range entries {
		title, d := describe(e)
		length := "-"
		if d > 0 {
			length = ui.Clock(d)
		}
		rows[i] = fmt.Sprintf("%*d  %7s  %s", w, i+1, length, title)
	}
	header := fmt.Sprintf("%*s  %7s  %s", w, "#", "LENGTH", "TITLE")
	picked, err := out.MultiSelect("Videos", header, rows, func(n int) string {
		return fmt.Sprintf("%d of %d videos", n, len(entries))
	})
	for i := range picked {
		picked[i]++
	}
	return picked, err
}

// entryReporter shows a whole playlist entry (download and re-encode) as
// one progress step.
type entryReporter struct {
	label    string
	bar      *ui.Progress
	attempts int
}

func (r *entryReporter) Begin(s downloader.Stage) {
	if s != downloader.StageDownload {
		return
	}
	r.attempts++
	if r.attempts > 1 {
		out.Warn("stream URL expired, retrying with fresh URLs")
	}
	r.bar = out.StartProgress(r.label)
}

func (r *entryReporter) Bytes(done, total int64)         { r.bar.Bytes(done, total) }
func (r *entryReporter) Media(done, total time.Duration) { r.bar.Media(done, total) }

func (r *entryReporter) End(_ downloader.Stage, err error) {
	if err != nil {
		r.bar.Fail()
		r.bar = nil
	}
}

// fail marks the entry as failed if its bar has not already been closed.
func (r *entryReporter) fail(err error) {
	if r.bar != nil {
		r.bar.Fail()
		r.bar = nil
		return
	}
	if r.attempts == 0 {
		// It failed before downloading (e.g. the video is unavailable).
		out.Task(r.label, r.label)(err)
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
