// Package generic finds and downloads the audio and video of any web page,
// like yt-dlp's generic extractor: links to media files, HLS and DASH
// manifests, podcast feeds, and pages that embed a player (HTML5 tags,
// JW Player, Video.js, JSON-LD, Open Graph, iframes, ...).
package generic

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	userAgent   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	pageTimeout = 25 * time.Second
	maxPage     = 32 << 20 // bytes of HTML, JSON or manifest read at most
)

// Client fetches pages and media. Cookies that a page sets are kept for the
// requests that follow, since some CDNs check them.
type Client struct {
	http  *http.Client
	conns int

	mu        sync.Mutex
	playlists map[string]*hlsPlaylist // by URL
	plainUA   map[string]bool         // hosts that reject a browser's User-Agent
}

// NewClient returns a client that downloads over the given number of
// parallel connections.
func NewClient(connections int) *Client {
	if connections < 1 {
		connections = 8
	}
	jar, _ := cookiejar.New(nil) // never fails without options
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = connections * 2
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.ReadBufferSize = 64 << 10
	// Parallel HTTP/1.1 connections download faster than HTTP/2 streams
	// sharing one, and sizes are only exact without transparent gzip.
	tr.ForceAttemptHTTP2 = false
	tr.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	return &Client{http: &http.Client{Transport: tr, Jar: jar}, conns: connections, playlists: make(map[string]*hlsPlaylist), plainUA: make(map[string]bool)}
}

// StatusError is an unexpected HTTP status.
type StatusError struct {
	Code int
	URL  string
	bot  bool
	wait time.Duration // from Retry-After
}

// retryAfter reads how long the server asks to wait, up to a minute.
func retryAfter(h http.Header) time.Duration {
	s, _ := strconv.Atoi(h.Get("Retry-After"))
	return time.Duration(min(max(s, 0), 60)) * time.Second
}

func (e *StatusError) Error() string {
	host := e.URL
	if u, err := url.Parse(e.URL); err == nil {
		host = u.Host
	}
	if e.bot {
		return fmt.Sprintf("%s blocks automated downloads with a browser check (HTTP %d)", host, e.Code)
	}
	switch e.Code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Sprintf("%s refused the request (HTTP %d); it may need a login or be blocked in your region", host, e.Code)
	case http.StatusNotFound, http.StatusGone:
		return fmt.Sprintf("nothing found at this address (HTTP %d from %s)", e.Code, host)
	case http.StatusTooManyRequests:
		return fmt.Sprintf("%s is limiting requests (HTTP 429); try again in a while", host)
	}
	return fmt.Sprintf("%s answered HTTP %d", host, e.Code)
}

func (c *Client) request(ctx context.Context, rawURL, referer string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return nil, fmt.Errorf("unsupported URL %q", rawURL)
	}
	c.mu.Lock()
	plain := c.plainUA[req.URL.Host]
	c.mu.Unlock()
	if !plain { // else Go's own User-Agent
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Sec-Fetch-Mode", "navigate")
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Accept-Encoding", "identity")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	return req, nil
}

// do sends a request. Some sites block clients that call themselves a
// browser without being one, and accept them when they do not: a refused
// request is repeated once with Go's own User-Agent, which is then kept for
// that host if it helped.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil || resp.StatusCode != http.StatusForbidden || req.Header.Get("User-Agent") == "" {
		return resp, err
	}
	host := resp.Request.URL.Host
	again := req.Clone(req.Context())
	again.Header.Del("User-Agent")
	again.Header.Del("Sec-Fetch-Mode")
	second, err := c.http.Do(again)
	if err != nil {
		return resp, nil
	}
	if second.StatusCode >= 400 {
		second.Body.Close()
		return resp, nil
	}
	resp.Body.Close()
	c.mu.Lock()
	c.plainUA[host], c.plainUA[req.URL.Host] = true, true
	c.mu.Unlock()
	return second, nil
}

// response is the start of a fetched resource: headers and the first bytes.
type response struct {
	*http.Response
	url    *url.URL // after redirects
	head   []byte
	body   io.Reader // includes head
	cancel func()
}

func (r *response) Close() {
	r.cancel()
	r.Body.Close()
}

// open requests rawURL and reads enough to tell what it is. The caller must
// close the response.
func (c *Client) open(ctx context.Context, rawURL, referer string) (*response, error) {
	ctx, cancel := context.WithTimeout(ctx, pageTimeout)
	req, err := c.request(ctx, rawURL, referer)
	if err != nil {
		cancel()
		return nil, err
	}
	resp, err := c.do(req)
	var dns *net.DNSError
	if err != nil && ctx.Err() == nil && !errors.As(err, &dns) {
		resp, err = c.do(req) // a dropped connection is often a one-off
	}
	if err != nil {
		cancel()
		return nil, plainError(err)
	}
	r := &response{Response: resp, url: resp.Request.URL, cancel: cancel}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		r.Close()
		return nil, &StatusError{Code: resp.StatusCode, URL: r.url.String(),
			bot: resp.Header.Get("Cf-Mitigated") == "challenge" || bytes.Contains(head, []byte("Attention Required! | Cloudflare"))}
	}
	br := bufio.NewReaderSize(resp.Body, 16<<10)
	r.head, _ = br.Peek(1024)
	r.body = br
	return r, nil
}

// text reads the rest of a text resource.
func (r *response) text() (string, error) {
	b, err := io.ReadAll(io.LimitReader(r.body, maxPage))
	if err != nil {
		return "", plainError(err)
	}
	return string(b), nil
}

// get fetches a text resource and returns it with its final URL.
func (c *Client) get(ctx context.Context, rawURL, referer string) (string, *url.URL, error) {
	r, err := c.open(ctx, rawURL, referer)
	if err != nil {
		return "", nil, err
	}
	defer r.Close()
	s, err := r.text()
	return s, r.url, err
}

// plainError drops the "Get "url":" prefix of net/http errors.
func plainError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the site took too long to answer")
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// absolute resolves ref against base. It returns "" for anything that is
// not an http(s) URL.
func absolute(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsAny(ref, "<>{}\"\n") {
		return ""
	}
	u, err := url.Parse(strings.ReplaceAll(ref, " ", "%20"))
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

// readFull reads until b is full or r ends, whichever comes first.
func readFull(r io.Reader, b []byte) (int, error) {
	n, err := io.ReadFull(r, b)
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}
