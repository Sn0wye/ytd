package generic

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxAttempts  = 6
	stallTimeout = 20 * time.Second // give up on a connection that sends nothing
	minChunk     = 1 << 20
	maxJoined    = 8 << 20 // consecutive byte ranges fetched in one request
)

// Job is one format to download into Path.
type Job struct {
	Format Format
	Path   string
	// Segment, if set, is also given every segment of a stream, in order.
	Segment func([]byte) error
}

// Result says what a job turned out to be, which for HLS is only known once
// its playlist is read.
type Result struct {
	Ext string
}

// Progress reports downloaded and total bytes across all jobs. The total of
// segmented streams is an estimate that settles as they download.
type Progress func(done, total int64)

// counter tracks one job's progress.
type counter struct {
	done  atomic.Int64
	total atomic.Int64
}

// Download runs the jobs at once over c's connections. progress (optional)
// is called from one goroutine, a few times per second and once at the end.
func (c *Client) Download(ctx context.Context, jobs []Job, progress Progress) ([]Result, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	slots := make(chan struct{}, c.conns)
	counters := make([]counter, len(jobs))
	results := make([]Result, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		counters[i].total.Store(j.Format.Size)
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := &download{c: c, job: j, count: &counters[i], slots: slots}
			ext, err := d.run(ctx)
			if err != nil {
				cancel(err)
			}
			results[i].Ext = ext
		}()
	}

	report := func(final bool) {
		var done, total int64
		for i := range counters {
			d := counters[i].done.Load()
			done += d
			total += max(counters[i].total.Load(), d)
		}
		if final {
			total = done
		}
		progress(done, total)
	}
	finished := make(chan struct{})
	reporter := make(chan struct{})
	go func() {
		defer close(reporter)
		if progress == nil {
			return
		}
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				report(false)
			case <-finished:
				report(ctx.Err() == nil)
				return
			}
		}
	}()
	wg.Wait()
	close(finished)
	<-reporter
	return results, context.Cause(ctx)
}

type download struct {
	c     *Client
	job   Job
	count *counter
	slots chan struct{} // connections shared by all jobs
	pace  pace
}

func (d *download) run(ctx context.Context) (ext string, err error) {
	f, err := os.Create(d.job.Path)
	if err != nil {
		return "", err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	switch format := d.job.Format; {
	case format.File != "":
		return format.Ext, d.file(ctx, f)
	case format.HLS != "":
		p, err := d.c.playlist(ctx, format.HLS, format.Referer)
		if err != nil {
			return "", err
		}
		if ext = "ts"; p.fmp4 {
			ext = "mp4"
		}
		return ext, d.segments(ctx, f, p.segments)
	default:
		return format.Ext, d.segments(ctx, f, format.Segments)
	}
}

func (d *download) acquire(ctx context.Context) error {
	select {
	case d.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (d *download) release() { <-d.slots }

// fetch requests bytes [off, end] of a URL (end < 0 for all of it) and
// passes the body to read, which must return an error for a short one.
// onHeader, if set, sees the response first.
func (d *download) fetch(ctx context.Context, rawURL string, off, end int64, onHeader func(*http.Response) error, read func(io.Reader) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := d.c.request(ctx, rawURL, d.job.Format.Referer)
	if err != nil {
		return err
	}
	if end >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end))
	}
	watchdog := time.AfterFunc(2*stallTimeout, func() { cancel(errStalled) })
	defer watchdog.Stop()
	resp, err := d.c.do(req)
	if err != nil {
		return stalled(ctx, plainError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return &StatusError{Code: resp.StatusCode, URL: rawURL, wait: retryAfter(resp.Header)}
	}
	if onHeader != nil {
		if err := onHeader(resp); err != nil {
			return err
		}
	}
	return stalled(ctx, read(&watchedReader{resp.Body, watchdog}))
}

var errStalled = errors.New("the server stopped sending data")

// stalled replaces the cancellation error caused by the watchdog, so it is
// retried like any other network error.
func stalled(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errStalled) {
		return errStalled
	}
	return err
}

type watchedReader struct {
	io.Reader
	watchdog *time.Timer
}

func (r *watchedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.watchdog.Reset(stallTimeout)
	}
	return n, err
}

// overloaded reports whether a server is refusing the number of connections
// rather than the request itself.
func overloaded(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusForbidden, 509:
		return true
	}
	return false
}

// permanent reports whether retrying is pointless.
func permanent(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code >= 400 && se.Code < 500 && se.Code != http.StatusRequestTimeout && se.Code != http.StatusTooManyRequests
	}
	return errors.Is(err, errRangeIgnored)
}

// retryWait is the wait after the first failure.
var retryWait = 250 * time.Millisecond

// retry runs try until it works, waiting longer after each failure. progress
// tells whether the failed attempt got any data, which resets the count.
func retry(ctx context.Context, try func() (progress bool, err error)) error {
	for attempt := 1; ; attempt++ {
		progress, err := try()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if permanent(err) {
			return err
		}
		if progress {
			attempt = 1
		}
		if attempt >= maxAttempts {
			return fmt.Errorf("download failed after %d attempts: %w", attempt, err)
		}
		wait := time.Duration(attempt*attempt) * retryWait
		if overloaded(err) {
			wait *= 4
		}
		var se *StatusError
		if errors.As(err, &se) {
			wait = max(wait, se.wait)
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

var errRangeIgnored = errors.New("the server stopped honouring byte ranges")

// segments downloads the pieces of a stream in parallel and appends them to
// f in order. Pieces that arrive early wait in memory, a few per connection
// at most.
func (d *download) segments(ctx context.Context, f *os.File, list []Segment) error {
	list = joinRanges(list)
	var duration float64
	for _, s := range list {
		duration += s.Duration
	}
	keys := &keyring{keys: make(map[string][]byte)}

	workers := min(d.c.conns, len(list))
	ready := make([]chan []byte, len(list))
	for i := range ready {
		ready[i] = make(chan []byte, 1)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	window := make(chan struct{}, 2*workers)
	var next atomic.Int64
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel(nil)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case window <- struct{}{}:
				case <-ctx.Done():
					return
				}
				i := int(next.Add(1)) - 1
				if i >= len(list) {
					return
				}
				b, err := d.segment(ctx, list[i], keys)
				if err != nil {
					cancel(fmt.Errorf("segment %d of %d: %w", i+1, len(list), err))
					return
				}
				ready[i] <- b
			}
		}()
	}

	var written int64
	var played float64
	for i := range list {
		var b []byte
		select {
		case b = <-ready[i]:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		if _, err := f.Write(b); err != nil {
			return err
		}
		if d.job.Segment != nil {
			if err := d.job.Segment(b); err != nil {
				return err
			}
		}
		written += int64(len(b))
		if played += list[i].Duration; played > 0 {
			d.count.total.Store(int64(float64(written) * max(duration/played, 1)))
		}
		ready[i] = nil
		<-window
	}
	return nil
}

// joinRanges merges consecutive byte ranges of the same file, so a stream
// cut into many small pieces takes few requests.
func joinRanges(list []Segment) []Segment {
	var out []Segment
	for _, s := range list {
		if n := len(out); n > 0 {
			p := &out[n-1]
			if p.key == nil && s.key == nil && p.Len > 0 && s.Len > 0 && p.URL == s.URL && p.Off+p.Len == s.Off && p.Len+s.Len <= maxJoined {
				p.Len += s.Len
				p.Duration += s.Duration
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// segment fetches and decrypts one segment.
func (d *download) segment(ctx context.Context, s Segment, keys *keyring) ([]byte, error) {
	if s.URL == "" {
		return nil, errors.New("it has no address")
	}
	off, end := int64(0), int64(-1)
	if s.Len > 0 {
		off, end = s.Off, s.Off+s.Len-1
	}
	once := func(ctx context.Context) (buf []byte, err error) {
		skip, n := int64(0), 0
		err = d.fetch(ctx, s.URL, off, end, func(resp *http.Response) error {
			want := s.Len
			if want == 0 {
				want = resp.ContentLength
			} else if resp.StatusCode == http.StatusOK {
				skip = s.Off // the server sent the whole file
			}
			if want > 1<<30 {
				return fmt.Errorf("unreasonable size (%d bytes)", want)
			}
			buf = make([]byte, max(want, 0))
			return nil
		}, func(body io.Reader) error {
			if skip > 0 {
				if _, err := io.CopyN(io.Discard, body, skip); err != nil {
					return err
				}
			}
			counted := &countedReader{r: body, n: &n, done: &d.count.done}
			if len(buf) > 0 {
				_, err := io.ReadFull(counted, buf)
				return err
			}
			var err error
			buf, err = io.ReadAll(io.LimitReader(counted, 1<<30))
			return err
		})
		if err != nil {
			d.count.done.Add(int64(-n))
		}
		return buf, err
	}
	var buf []byte
	err := retry(ctx, func() (_ bool, err error) {
		if err := d.acquire(ctx); err != nil {
			return false, err
		}
		defer d.release()
		buf, err = d.pace.race(ctx, once)
		return false, err
	})
	if err != nil || s.key == nil {
		return buf, err
	}
	key, err := keys.get(ctx, d, s.key.url)
	if err != nil {
		return nil, fmt.Errorf("could not get the decryption key: %w", err)
	}
	return decrypt(buf, key, s.key.iv)
}

// pace knows how long the segments of a stream usually take, to tell when a
// request is stuck. The rest of the stream waits for it, so a second request
// is worth more than waiting for the first to time out.
type pace struct {
	mu      sync.Mutex
	typical time.Duration
	extra   int // second requests running
}

const maxExtra = 2

func (p *pace) stuck(took time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.typical == 0 || took < max(2*time.Second, 4*p.typical) || p.extra >= maxExtra {
		return false
	}
	p.extra++
	return true
}

// race runs try, and once more if it takes far longer than usual. The first
// to succeed wins.
func (p *pace) race(ctx context.Context, try func(context.Context) ([]byte, error)) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		b   []byte
		err error
	}
	results := make(chan result, 2)
	run := func() {
		b, err := try(ctx)
		results <- result{b, err}
	}
	start := time.Now()
	go run()
	running, second := 1, false
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if !second && p.stuck(time.Since(start)) {
				second = true
				running++
				go run()
			}
		case r := <-results:
			running--
			if r.err != nil && running > 0 {
				continue
			}
			cancel()
			for ; running > 0; running-- {
				<-results
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if second {
				p.extra--
			}
			if took := time.Since(start); r.err == nil && !second {
				if p.typical == 0 {
					p.typical = took
				}
				p.typical += (took - p.typical) / 8
			}
			return r.b, r.err
		}
	}
}

type countedReader struct {
	r    io.Reader
	n    *int
	done *atomic.Int64
}

func (c *countedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += n
	c.done.Add(int64(n))
	return n, err
}

// keyring fetches each decryption key once.
type keyring struct {
	mu   sync.Mutex
	keys map[string][]byte
}

func (k *keyring) get(ctx context.Context, d *download, rawURL string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if b := k.keys[rawURL]; b != nil {
		return b, nil
	}
	var key []byte
	err := retry(ctx, func() (bool, error) {
		return false, d.fetch(ctx, rawURL, 0, -1, nil, func(body io.Reader) (err error) {
			key, err = io.ReadAll(io.LimitReader(body, 1024))
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	if len(key) != 16 {
		return nil, fmt.Errorf("it has %d bytes instead of 16", len(key))
	}
	k.keys[rawURL] = key
	return key, nil
}

// decrypt undoes AES-128-CBC with PKCS#7 padding in place.
func decrypt(b, key []byte, iv [16]byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 || len(b)%aes.BlockSize != 0 {
		return nil, errors.New("encrypted segment is cut short")
	}
	cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(b, b)
	pad := int(b[len(b)-1])
	if pad < 1 || pad > aes.BlockSize {
		return b, nil // some packagers leave the padding out
	}
	return b[:len(b)-pad], nil
}
