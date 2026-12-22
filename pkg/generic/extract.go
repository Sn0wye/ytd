package generic

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sn0wye/ytd/pkg/youtube"
)

// ErrNoMedia is returned when nothing downloadable was found.
var ErrNoMedia = errors.New("no video or audio found on this page")

const (
	maxDepth   = 2  // embedded pages followed inside embedded pages
	maxResolve = 12 // entries checked up front; the rest when downloaded
	maxFrames  = 8
)

// Page is what was found at an address: one entry for most pages, several
// for feeds and pages with more than one video.
type Page struct {
	Title   string
	Entries []*Entry
}

// Entry is one video or audio. Client.Media gives its formats.
type Entry struct {
	Title    string
	Author   string
	Duration time.Duration
	YouTube  string // video ID, if it is a YouTube video

	sources    []source
	candidates []candidate // formats to check, from a site's own API
	anyOne     bool        // the sources are equivalent: use the first that works
	decoration bool        // a background loop rather than content
	referer    string      // the page it was found on
	pageTitle  string      // title of the embedded page it was found on
	media      *Media
}

// IsURL reports whether input looks like a web address. A bare host needs a
// path or a dot-separated name, so video IDs and typos do not count.
func IsURL(input string) bool {
	if scheme, _, ok := strings.Cut(input, "://"); ok {
		scheme = strings.ToLower(scheme)
		return scheme == "http" || scheme == "https"
	}
	return bareHost.MatchString(input)
}

var bareHost = regexp.MustCompile(`^(?i)(?:[a-z0-9-]+\.)+[a-z]{2,}(?::\d+)?(?:[/?#]|$)`)

// Find looks for media at input, which is the address of a page, a media
// file, a manifest or a feed.
func (c *Client) Find(ctx context.Context, input string) (*Page, error) {
	if !strings.Contains(input, "://") {
		input = "https://" + input
	}
	page, err := c.visit(ctx, input, "", 0)
	if err != nil {
		return nil, err
	}
	for _, e := range page.Entries {
		if e.Title != "" {
			continue
		}
		if e.Title = page.Title; len(page.Entries) > 1 || e.Title == "" {
			if e.Title = e.pageTitle; e.Title == "" && len(e.sources) > 0 {
				e.Title = nameFromURL(e.sources[0].url)
			}
		}
	}
	return page, nil
}

// visit fetches an address and finds the media in it.
func (c *Client) visit(ctx context.Context, rawURL, referer string, depth int) (*Page, error) {
	if data := playerData(rawURL); data != rawURL {
		referer, rawURL = rawURL, data // as if the player's script asked for it
	}
	if id := youtubeID(rawURL); id != "" {
		return &Page{Entries: []*Entry{{YouTube: id}}}, nil
	}
	if page, ok, err := c.site(ctx, rawURL, depth); ok {
		return page, err
	}
	r, err := c.open(ctx, rawURL, referer)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if final := r.url.String(); final != rawURL { // a short link
		if id := youtubeID(final); id != "" {
			return &Page{Entries: []*Entry{{YouTube: id}}}, nil
		}
		if page, ok, err := c.site(ctx, final, depth); ok {
			return page, err
		}
	}

	kind := r.kind()
	if kind != "" && kind != "m3u8" && kind != "mpd" {
		e := &Entry{media: &Media{Formats: []Format{r.file(kind, referer)}}, Title: r.name()}
		return &Page{Title: e.Title, Entries: []*Entry{e}}, nil
	}
	body, err := r.text()
	if err != nil {
		return nil, err
	}
	if kind != "" {
		m, err := c.manifest(ctx, kind, body, r.url, referer)
		if err != nil {
			return nil, err
		}
		e := &Entry{media: m, Title: nameFromURL(rawURL)}
		return &Page{Title: e.Title, Entries: []*Entry{e}}, nil
	}

	if strings.HasPrefix(strings.TrimLeft(body[:min(len(body), 256)], "\ufeff \r\n\t"), "<") {
		var page *Page
		switch xmlRoot(body) {
		case "rss":
			page = parseFeed(body, r.url)
		case "playlist":
			page = parseXSPF(body, r.url)
		case "mpd":
			m, err := c.manifest(ctx, "mpd", body, r.url, referer)
			if err != nil {
				return nil, err
			}
			return &Page{Entries: []*Entry{{media: m, Title: nameFromURL(rawURL)}}}, nil
		}
		if page != nil {
			if len(page.Entries) == 0 {
				return nil, ErrNoMedia
			}
			if page.Entries, err = c.check(ctx, page.Entries, r.url.String(), depth); len(page.Entries) == 0 {
				return nil, err
			}
			return page, nil
		}
	}
	if strings.Contains(body, "<title>DPG Media Privacy Gate</title>") {
		// Dutch news sites: the page itself comes once the gate's cookies are set.
		if body, _, err = c.get(ctx, rawURL, referer); err != nil {
			return nil, err
		}
	}
	return c.search(ctx, newDocument(body, r.url), r.Header.Get("Refresh"), depth)
}

// search tries the ways a page can hold media, from explicit to loose, and
// returns what the first one that leads to something found.
func (c *Client) search(ctx context.Context, d *document, refresh string, depth int) (*Page, error) {
	meta := d.metas()
	page := &Page{Title: d.title(meta)}
	found := ErrNoMedia
	try := func(entries []*Entry) bool {
		if len(entries) == 0 || ctx.Err() != nil {
			return false
		}
		ok, err := c.check(ctx, entries, d.base.String(), depth)
		if errors.Is(err, ErrDRM) || errors.Is(err, ErrLive) {
			found = err // explains more than "nothing found"
		}
		page.Entries = ok
		return len(ok) > 0
	}

	if trimmed := strings.TrimSpace(d.html); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if v, ok := parseJS(trimmed); ok && try(d.playerEntries(v, 0)) {
			return page, nil
		}
	}
	embeds, decoration := d.embeds()
	frames, otherFrames := d.iframes()
	if depth >= maxDepth {
		frames, otherFrames = nil, nil
	}
	files, playerPages := d.linkedData()
	cardFiles, cardPages := d.cards(meta)
	if try(embeds) || try(frames[:min(len(frames), maxFrames)]) || try(d.players()) || try(files) || try(d.fileFields()) || try(cardFiles) {
		return page, nil
	}
	if u := d.refresh(meta, refresh); u != "" && depth < maxDepth {
		if p, err := c.visit(ctx, u, d.base.String(), depth+1); err == nil {
			return p, nil
		}
	}
	if depth < maxDepth {
		if try(playerPages) || try(cardPages) || try(otherFrames[:min(len(otherFrames), maxFrames)]) {
			return page, nil
		}
	}
	if try(d.loose()) || try(decoration) {
		return page, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, found
}

// check resolves entries in parallel and returns the ones that work, with
// the entries of embedded pages in place of the page. In a long list only
// some are checked.
func (c *Client) check(ctx context.Context, entries []*Entry, referer string, depth int) ([]*Entry, error) {
	n := min(len(entries), maxResolve)
	results := make([][]*Entry, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, e := range entries {
		e.referer = referer
		if i >= n {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = c.expand(ctx, e, depth)
		}()
	}
	wg.Wait()
	var out []*Entry
	seen := make(map[string]bool)
	for _, list := range results {
		for _, e := range list {
			if e.YouTube != "" && seen[e.YouTube] {
				continue
			}
			seen[e.YouTube] = true
			out = append(out, e)
		}
	}
	if len(out) > 0 || len(entries) > n {
		return append(out, entries[n:]...), nil
	}
	var err error
	for _, e := range errs {
		if err == nil || errors.Is(e, ErrDRM) || errors.Is(e, ErrLive) {
			err = e
		}
	}
	return nil, err
}

// expand resolves one entry. An entry that is an embedded page becomes the
// entries found there.
func (c *Client) expand(ctx context.Context, e *Entry, depth int) ([]*Entry, error) {
	if len(e.sources) == 0 || !e.sources[0].page {
		_, err := c.Media(ctx, e)
		if err != nil {
			return nil, err
		}
		return []*Entry{e}, nil
	}
	page, err := c.visit(ctx, e.sources[0].url, e.referer, depth+1)
	if err != nil {
		return nil, err
	}
	for _, sub := range page.Entries {
		if sub.pageTitle == "" {
			sub.pageTitle = page.Title
		}
		if len(page.Entries) == 1 && e.Title != "" {
			sub.Title, sub.Author = e.Title, e.Author
			sub.Duration = max(sub.Duration, e.Duration)
		}
	}
	return page.Entries, nil
}

// Media returns the formats of an entry, fetching manifests as needed.
func (c *Client) Media(ctx context.Context, e *Entry) (*Media, error) {
	if e.media == nil {
		m, err := c.resolve(ctx, e)
		if err != nil {
			return nil, err
		}
		e.media = m
	}
	m := e.media
	m.Title, m.Author, m.YouTube = e.Title, e.Author, e.YouTube
	if m.Duration == 0 {
		m.Duration = e.Duration
	}
	return m, nil
}

func (c *Client) resolve(ctx context.Context, e *Entry) (*Media, error) {
	if e.YouTube != "" {
		return &Media{}, nil
	}
	if len(e.candidates) > 0 {
		return c.pick(ctx, e.candidates, e.referer)
	}
	if len(e.sources) > 0 && e.sources[0].page { // from a feed, not checked before
		page, err := c.visit(ctx, e.sources[0].url, e.referer, 1)
		if err != nil {
			return nil, err
		}
		m, err := c.Media(ctx, page.Entries[0])
		if err == nil {
			e.YouTube = m.YouTube
		}
		return m, err
	}
	list := make([]*Media, len(e.sources))
	errs := make([]error, len(e.sources))
	var wg sync.WaitGroup
	for i, s := range e.sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list[i], errs[i] = c.source(ctx, s, e.referer)
		}()
	}
	wg.Wait()
	m := &Media{}
	for _, x := range list {
		if x == nil {
			continue
		}
		m.Formats = append(m.Formats, x.Formats...)
		m.Duration = max(m.Duration, x.Duration)
		if e.anyOne {
			break
		}
	}
	if len(m.Formats) == 0 {
		return nil, errors.Join(errs[:min(len(errs), 1)]...)
	}
	return m, nil
}

// source checks one address and reads its formats.
func (c *Client) source(ctx context.Context, s source, referer string) (*Media, error) {
	kind := s.ext
	if x := urlExt(s.url); kind == "" || x == "m3u8" || x == "mpd" {
		kind = x
	}
	if kind != "m3u8" && kind != "mpd" {
		size, actual, final, err := c.probe(ctx, s.url, referer)
		if err != nil {
			return nil, err
		}
		if actual != "m3u8" && actual != "mpd" {
			if actual == "" {
				if actual = kind; actual == "" {
					return nil, ErrNoMedia
				}
			}
			f := Format{File: final, Ext: actual, Size: size, Width: s.width, Height: s.height, Label: s.label, Referer: referer}
			f.HasVideo, f.HasAudio = mediaExts[actual] && !s.audio, true
			return &Media{Formats: []Format{f}}, nil
		}
		kind = actual
	}
	body, base, err := c.get(ctx, s.url, referer)
	if err != nil {
		return nil, err
	}
	return c.manifest(ctx, kind, body, base, referer)
}

// probe asks for the first bytes of a file to learn its size and type. The
// type is "" if the file does not say and the caller knows better; a web
// page instead of a file is an error.
func (c *Client) probe(ctx context.Context, rawURL, referer string) (size int64, ext, final string, err error) {
	ctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	req, err := c.request(ctx, rawURL, referer)
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("Range", "bytes=0-1023")
	resp, err := c.do(req)
	if err != nil {
		return 0, "", "", plainError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, "", "", &StatusError{Code: resp.StatusCode, URL: resp.Request.URL.String()}
	}
	r := &response{Response: resp, url: resp.Request.URL}
	head := make([]byte, 1024)
	n, _ := readFull(resp.Body, head)
	r.head = head[:n]
	if ext = r.kind(); ext == "" && looksLikeText(r.head) {
		return 0, "", "", ErrNoMedia
	}
	return r.size(), ext, r.url.String(), nil
}

func looksLikeText(b []byte) bool {
	s := strings.TrimLeft(string(b), "\ufeff \r\n\t")
	return s == "" || s[0] == '<' || s[0] == '{'
}

// manifest reads the formats of an HLS or DASH manifest. The best quality is
// looked at more closely, since only its playlist tells the duration and
// whether the stream is live or protected.
func (c *Client) manifest(ctx context.Context, kind, body string, base *url.URL, referer string) (*Media, error) {
	if kind == "mpd" {
		formats, dur, err := parseMPD(body, base, referer)
		return &Media{Formats: formats, Duration: dur}, err
	}
	formats, err := hlsFormats(body, base, referer)
	if err != nil {
		return nil, err
	}
	m := &Media{Formats: formats}
	best := m.VideoFormats()
	if len(best) == 0 {
		best = m.AudioFormats()
	}
	if best[0].HLS == base.String() { // body is that playlist
		p, err := parseMediaPlaylist(body, base)
		if err != nil {
			return nil, err
		}
		c.keep(best[0].HLS, p)
	}
	p, err := c.playlist(ctx, best[0].HLS, referer)
	if err != nil {
		return nil, err
	}
	m.Duration = p.duration
	for i := range m.Formats {
		f := &m.Formats[i]
		f.Size = int64(float64(f.Bitrate) / 8 * p.duration.Seconds())
		if p.fmp4 {
			f.Ext = "mp4"
		}
	}
	return m, nil
}

// kind tells what a response is: a media extension, m3u8, mpd, or "" for
// text to search.
func (r *response) kind() string {
	head := strings.TrimPrefix(string(r.head), "\ufeff")
	if strings.HasPrefix(strings.TrimSpace(head), "#EXTM3U") {
		return "m3u8"
	}
	typ := r.Header.Get("Content-Type")
	byType, byURL, byMagic := mimeExt(typ), urlExt(r.url.String()), magicExt(r.head)
	if byType == "mpd" || (strings.Contains(head, "<MPD") && strings.HasPrefix(strings.TrimSpace(head), "<")) {
		return "mpd"
	}
	if byMagic == "" && looksLikeText(r.head) {
		return ""
	}
	if byType == "m3u8" || byURL == "m3u8" || byURL == "mpd" { // says manifest, but is not one
		byType, byURL = "", ""
	}
	// Servers get the type of a file wrong more often than its name.
	if byMagic != "" {
		same := map[string]string{"m4a": "mp4", "m4v": "mp4", "mov": "mp4", "m4b": "mp4", "3gp": "mp4", "ogv": "ogg", "oga": "ogg", "opus": "ogg", "weba": "webm"}
		if byURL != "" && (byURL == byMagic || same[byURL] == byMagic) {
			return byURL
		}
		if byType != "" && same[byType] == byMagic {
			return byType
		}
		return byMagic
	}
	if t, _, _ := strings.Cut(typ, "/"); t == "video" || t == "audio" || strings.HasPrefix(typ, "application/octet-stream") || strings.HasPrefix(typ, "binary/") {
		if byURL != "" {
			return byURL
		}
		return byType
	}
	return byType
}

// size returns the length of the whole file, or 0 if unknown.
func (r *response) size() int64 {
	if r.StatusCode == http.StatusPartialContent {
		return rangeTotal(r.Header.Get("Content-Range"))
	}
	return max(r.ContentLength, 0)
}

// rangeTotal reads the total from "bytes 0-99/1234", or 0.
func rangeTotal(h string) int64 {
	_, total, _ := strings.Cut(h, "/")
	n, _ := strconv.ParseInt(total, 10, 64)
	return n
}

func (r *response) file(ext, referer string) Format {
	return Format{File: r.url.String(), Ext: ext, Size: r.size(), HasVideo: mediaExts[ext], HasAudio: true, Referer: referer}
}

// name is the file name the server gives, without the extension.
func (r *response) name() string {
	if _, p, err := mime.ParseMediaType(r.Header.Get("Content-Disposition")); err == nil && p["filename"] != "" {
		n := path.Base(p["filename"])
		return strings.TrimSuffix(n, path.Ext(n))
	}
	return nameFromURL(r.Request.URL.String())
}

// nameFromURL makes a title from the last part of a URL. Manifests have
// names like master.m3u8, so for those the directory says more.
func nameFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	parts := strings.FieldsFunc(u.Path, func(r rune) bool { return r == '/' })
	for i := len(parts) - 1; i >= 0; i-- {
		n := strings.TrimSuffix(parts[i], path.Ext(parts[i]))
		if !dullName.MatchString(n) {
			return n
		}
	}
	return u.Hostname()
}

var dullName = regexp.MustCompile(`(?i)^(?:|index|master|main|manifest|playlist|stream|video|hls|dash|chunklist.*|prog_index|\d{1,4}p?)$`)

func youtubeID(rawURL string) string {
	if u, err := url.Parse(rawURL); err != nil || !IsYouTube(u.Hostname()) {
		return ""
	}
	id, _ := youtube.ExtractVideoID(rawURL)
	return id
}

// IsYouTube reports whether host belongs to YouTube.
func IsYouTube(host string) bool {
	host = strings.ToLower(host)
	for _, h := range []string{"youtube.com", "youtu.be", "youtube-nocookie.com"} {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// playerRules map the pages of widely embedded players to the address their
// scripts load the video from, for the players whose page does not hold it.
var playerRules = []struct {
	page *regexp.Regexp
	data string
}{
	{regexp.MustCompile(`^https?://(?:cdn|content)\.jw(?:player|platform)\.com/(?:players|manifests|previews|videos|v2/media)/(\w{8})\b.*`), "https://cdn.jwplayer.com/v2/media/$1"},
	{regexp.MustCompile(`^https?://(?:www\.)?vimeo\.com/(\d+)/?(?:\?.*)?$`), "https://player.vimeo.com/video/$1"},
	{regexp.MustCompile(`^https?://(?:[\w-]+\.)?wistia\.(?:com|net)/(?:embed/)?(?:iframe|medias)/(\w{10})\b.*`), "https://fast.wistia.com/embed/medias/$1.m3u8"},
	{regexp.MustCompile(`^https?://play\.vidyard\.com/(?:player/)?([\w-]{20,})\b.*`), "https://play.vidyard.com/player/$1.json"},
	{regexp.MustCompile(`^https?://streams\.bitmovin\.com/(\w+)/embed.*`), "https://streams.bitmovin.com/$1/config"},
	{regexp.MustCompile(`^https?://rutube\.ru/(?:play/embed|video)/(\w{32}).*`), "https://rutube.ru/api/play/options/$1/"},
	{regexp.MustCompile(`^https?://embed\.acast\.com/(?:\$/)?([\w-]+)/([\w-]+).*`), "https://feeder.acast.com/api/v1/shows/$1/episodes/$2?showInfo=true"},
	{regexp.MustCompile(`^https?://(?:www\.)?(?:vocaroo\.com|voca\.ro)/(?:embed/)?(\w{10,12})(?:\?.*)?$`), "https://media1.vocaroo.com/mp3/$1"},
	{regexp.MustCompile(`^https?://rumble\.com/embed/(?:\w+\.)?(\w+).*`), "https://rumble.com/embedJS/u3/?request=video&ver=2&v=$1"},
	{regexp.MustCompile(`^https?://(?:stream|player)\.mux\.com/(\w{20,})(?:\.m3u8)?(?:$|\?.*)`), "https://stream.mux.com/$1.m3u8"},
	{regexp.MustCompile(`^https?://((?:iframe\.|embed\.|watch\.)?videodelivery\.net|(?:[\w-]+\.)?cloudflarestream\.com)/([\w.-]{32,})(?:/iframe)?/?(?:\?.*)?$`), "https://videodelivery.net/$2/manifest/video.m3u8"},
}

func playerData(rawURL string) string {
	for _, r := range playerRules {
		if r.page.MatchString(rawURL) {
			return r.page.ReplaceAllString(rawURL, r.data)
		}
	}
	return rawURL
}
