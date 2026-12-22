package generic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	judgeAfter = 2 * time.Second // how long a connection runs before its speed counts
	setupCost  = 1.0             // seconds until a new request is at full speed
	maxRescues = 3               // times a chunk may change hands
)

// chunk is a byte range of a file. Its fields are guarded by parts.mu,
// because an idle connection can take over part of it.
type chunk struct {
	off, end int64 // what is left; end < 0 until the size is known
	from     int64 // where its connection started
	since    time.Time
	abort    context.CancelFunc
	rescues  int
}

// rate is the speed of the chunk's connection in bytes per second.
func (ch *chunk) rate() float64 {
	return float64(ch.off-ch.from) / max(time.Since(ch.since).Seconds(), 0.001)
}

// parts is a file being downloaded over several connections.
type parts struct {
	d   *download
	f   *os.File
	ask int64 // size of the first request, 0 for the whole file

	mu       sync.Mutex
	url      string // where the first request ended up after redirects
	total    int64
	size     int64 // of each new chunk
	next     int64 // start of the part no one has taken
	returned []*chunk
	running  map[*chunk]bool
	workers  int // connections still in use
}

// file downloads a plain file. The first request doubles as a probe: if the
// server honours ranges, the rest is fetched in parallel while it streams.
func (d *download) file(ctx context.Context, f *os.File) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	first := int64(minChunk)
	if size := d.job.Format.Size; size > 0 {
		first = chunkSize(size, d.c.conns)
	}
	p := &parts{d: d, f: f, url: d.job.Format.File, running: make(map[*chunk]bool), workers: 1}

	var wg sync.WaitGroup
	start := func(work func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := work(); err != nil {
				cancel(err)
			}
		}()
	}
	p.ask = first
	start(func() error {
		ch := &chunk{end: -1}
		return p.work(ctx, ch, func(resp *http.Response) error {
			if resp.StatusCode != http.StatusPartialContent {
				d.count.total.Store(max(resp.ContentLength, 0))
				return nil
			}
			total := rangeTotal(resp.Header.Get("Content-Range"))
			if total <= 0 {
				p.ask = 0
				return errors.New("the server sent a byte range of unknown size")
			}
			if err := f.Truncate(total); err != nil {
				return err
			}
			d.count.total.Store(total)
			p.mu.Lock()
			defer p.mu.Unlock()
			ch.end = min(first, total)
			p.url = resp.Request.URL.String()
			p.total, p.next, p.size = total, ch.end, chunkSize(total, d.c.conns)
			p.workers = int(min(int64(d.c.conns), 1+(total-ch.end+p.size-1)/p.size))
			for range p.workers - 1 {
				start(func() error { return p.work(ctx, nil, nil) })
			}
			return nil
		})
	})
	wg.Wait()
	return context.Cause(ctx)
}

// chunkSize gives every connection about two chunks. More of them would even
// out differences in speed better, but each costs a round trip, and servers
// that limit the number of requests refuse a long series.
func chunkSize(total int64, conns int) int64 {
	n := int64(conns) * 2
	return max((total+n-1)/n, minChunk)
}

// work downloads chunks over one connection until none is left, starting
// with ch if it is not nil. probe sees the responses while the end of ch is
// unknown, and sets it if the server honours ranges.
func (p *parts) work(ctx context.Context, ch *chunk, probe func(*http.Response) error) error {
	var got, seconds float64 // over all chunks of this connection
	for {
		if ch == nil {
			var err error
			if ch, err = p.take(ctx, got/max(seconds, 0.001)); ch == nil {
				return err
			}
		}
		left := false
		err := retry(ctx, func() (bool, error) {
			progress, err := p.fetch(ctx, ch, probe)
			if overloaded(err) && p.giveBack(ch) {
				left, err = true, nil
			}
			return progress, err
		})
		if err != nil || left {
			return err
		}
		p.mu.Lock()
		got += float64(ch.off - ch.from)
		seconds += time.Since(ch.since).Seconds()
		delete(p.running, ch)
		p.mu.Unlock()
		ch = nil
	}
}

// fetch requests what is left of ch and writes it to the file.
func (p *parts) fetch(ctx context.Context, ch *chunk, probe func(*http.Response) error) (progress bool, err error) {
	if err := p.d.acquire(ctx); err != nil {
		return false, err
	}
	defer p.d.release()
	req, abort := context.WithCancel(ctx)
	defer abort()

	p.mu.Lock()
	if ch.end >= 0 && ch.off >= ch.end { // taken over while it waited
		p.mu.Unlock()
		return true, nil
	}
	if ch.end < 0 && ch.off > 0 { // without ranges there is no resuming
		p.d.count.done.Add(-ch.off)
		ch.off = 0
	}
	url, off, last := p.url, ch.off, ch.end-1
	if ch.end < 0 {
		last = p.ask - 1
	}
	ch.from, ch.since, ch.abort = off, time.Now(), abort
	p.running[ch] = true
	p.mu.Unlock()

	err = p.d.fetch(req, url, off, last, func(resp *http.Response) error {
		if !ch.known(p) {
			return probe(resp)
		}
		if resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", off)) {
			return errRangeIgnored
		}
		p.mu.Lock()
		p.url = resp.Request.URL.String()
		p.mu.Unlock()
		return nil
	}, func(body io.Reader) error { return p.copy(ch, body) })

	p.mu.Lock()
	defer p.mu.Unlock()
	if ch.end >= 0 && ch.off >= ch.end {
		return true, nil // done, or taken over by another connection
	}
	var se *StatusError
	if original := p.d.job.Format.File; errors.As(err, &se) && url != original {
		if p.url == url {
			p.url = original // the redirect may have expired
		}
		return false, errRedirect
	}
	return ch.end >= 0 && ch.off > off, err
}

var errRedirect = errors.New("the address the server redirected to stopped working")

func (ch *chunk) known(p *parts) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return ch.end >= 0
}

var copyBuffers = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}

// copy writes body to the file up to the end of ch, which can move closer
// while it runs.
func (p *parts) copy(ch *chunk, body io.Reader) error {
	buf := copyBuffers.Get().(*[]byte)
	defer copyBuffers.Put(buf)
	off := ch.off // only this goroutine moves it
	for {
		n, err := body.Read(*buf)
		if n > 0 {
			// What goes past the end is the same data another connection
			// writes there, except at the end of the file.
			b := (*buf)[:n]
			if p.total > 0 {
				b = b[:min(int64(n), p.total-off)]
			}
			if _, werr := p.f.WriteAt(b, off); werr != nil {
				return werr
			}
			p.mu.Lock()
			if ch.end >= 0 {
				n = int(min(int64(n), max(ch.end-off, 0)))
			}
			off += int64(n)
			ch.off = off
			done := ch.end >= 0 && off >= ch.end
			p.mu.Unlock()
			p.d.count.done.Add(int64(n))
			if done {
				return nil
			}
		}
		if err == io.EOF {
			if ch.known(p) {
				return io.ErrUnexpectedEOF
			}
			if total := p.d.count.total.Load(); total > 0 && off < total {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// take returns the next chunk to download, or nil if all are done. speed is
// that of the asking connection.
func (p *parts) take(ctx context.Context, speed float64) (*chunk, error) {
	for {
		p.mu.Lock()
		ch := p.pick(speed)
		done := ch == nil && len(p.running) == 0
		if ch != nil {
			p.running[ch] = true
			ch.from, ch.since = ch.off, time.Now()
		}
		p.mu.Unlock()
		if ch != nil || done {
			return ch, nil
		}
		// The others are about to finish. If one slows down or is refused,
		// this connection helps.
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

func (p *parts) pick(speed float64) *chunk {
	if n := len(p.returned); n > 0 {
		ch := p.returned[n-1]
		p.returned = p.returned[:n-1]
		return ch
	}
	if p.next < p.total {
		ch := &chunk{off: p.next, end: min(p.next+p.size, p.total)}
		p.next = ch.end
		return ch
	}
	// Nothing new: share the rest of the chunk where that saves the most
	// time, so that one slow connection does not hold up the whole file.
	var victim *chunk
	var keep int64
	var saved float64
	for ch := range p.running {
		left := float64(ch.end - ch.off)
		if ch.end < 0 || left <= 0 || ch.rescues >= maxRescues || time.Since(ch.since) < judgeAfter {
			continue
		}
		rate := max(ch.rate(), 1)
		alone := left / rate
		// Both finish at the same time if each gets a share by its speed.
		shared := (left + speed*setupCost) / (rate + speed)
		if shared < 0.6*alone && alone-shared > saved {
			victim, keep, saved = ch, int64(rate*shared), alone-shared
		}
	}
	if victim == nil {
		return nil
	}
	ch := &chunk{off: victim.off + keep, end: victim.end, rescues: victim.rescues + 1}
	if keep < 64<<10 { // hardly moving: take all of it
		ch.off = victim.off
	}
	if victim.end = ch.off; ch.off == victim.off && victim.abort != nil {
		victim.abort()
	}
	return ch
}

// giveBack returns the chunk of a refused connection to the others, unless
// there is no other. A server that refuses so many connections gets fewer.
func (p *parts) giveBack(ch *chunk) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers <= 1 {
		return false
	}
	p.workers--
	delete(p.running, ch)
	ch.abort = nil
	p.returned = append(p.returned, ch)
	return true
}
