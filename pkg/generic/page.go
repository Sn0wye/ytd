package generic

import (
	"html"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// source is an address found in a page that should lead to media.
type source struct {
	url    string
	ext    string // expected type, "" if unknown
	page   bool   // an embedded player page rather than media
	audio  bool
	width  int
	height int
	label  string
}

// document is a fetched page prepared for searching.
type document struct {
	base *url.URL
	html string // as received
	text string // with entities and escaped slashes decoded, for scripts
}

func newDocument(body string, base *url.URL) *document {
	d := &document{base: base, html: body}
	if m := baseTag.FindStringSubmatch(body); m != nil {
		if u, err := base.Parse(html.UnescapeString(attributes(m[0])["href"])); err == nil {
			d.base = u
		}
	}
	d.text = strings.NewReplacer(`\/`, `/`, `\u002F`, `/`, `\u002f`, `/`, `\u0026`, `&`, `&amp;`, `&`,
		`&quot;`, `"`, `&#34;`, `"`, `&#034;`, `"`, `&#39;`, `'`, `&#47;`, `/`, `&#x2F;`, `/`).Replace(body)
	return d
}

func (d *document) abs(ref string) string { return absolute(d.base, html.UnescapeString(ref)) }

var (
	baseTag    = regexp.MustCompile(`(?i)<base\s[^>]*href[^>]*>`)
	attrRe     = regexp.MustCompile(`([a-zA-Z_:@][-a-zA-Z0-9_:.]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?`)
	metaTag    = regexp.MustCompile(`(?i)<meta\s[^>]*>`)
	titleTag   = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	mediaTag   = regexp.MustCompile(`(?i)<(?:amp-)?(video|audio)(?:\s[^>]*)?>`)
	mediaEnd   = regexp.MustCompile(`(?i)</(?:amp-)?(?:video|audio)\s*>`)
	sourceTag  = regexp.MustCompile(`(?i)<source\s[^>]*>`)
	iframeTag  = regexp.MustCompile(`(?i)<(?:iframe|embed|amp-iframe)\s[^>]*>`)
	heightText = regexp.MustCompile(`(?i)(?:^|\D)(144|180|240|270|288|360|396|404|432|480|504|540|576|720|900|1080|1440|2160|4320|\d{3,4}p)`)
	refreshURL = regexp.MustCompile(`(?i)^\s*\d*\s*;\s*url\s*=\s*['"]?([^'"]+)`)
)

// attributes parses the attributes of a tag, decoding entities.
func attributes(tag string) map[string]string {
	out := make(map[string]string)
	_, rest, _ := strings.Cut(strings.TrimSuffix(tag, ">"), " ")
	for _, m := range attrRe.FindAllStringSubmatch(rest, -1) {
		k := strings.ToLower(m[1])
		if _, dup := out[k]; !dup {
			out[k] = html.UnescapeString(m[2] + m[3] + m[4])
		}
	}
	return out
}

func first(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	return ""
}

// metas returns the content of the page's meta tags by property or name.
func (d *document) metas() map[string][]string {
	out := make(map[string][]string)
	for _, tag := range metaTag.FindAllString(d.html, -1) {
		a := attributes(tag)
		k, v := strings.ToLower(first(a, "property", "name", "itemprop", "http-equiv")), first(a, "content", "value")
		if k != "" && v != "" {
			out[k] = append(out[k], v)
		}
	}
	return out
}

func (d *document) title(meta map[string][]string) string {
	for _, k := range []string{"og:title", "twitter:title"} {
		if v := meta[k]; len(v) > 0 {
			return cleanText(v[0])
		}
	}
	if m := titleTag.FindStringSubmatch(d.html); m != nil {
		return cleanText(m[1])
	}
	return ""
}

// embeds finds YouTube videos, known widgets and HTML5 media elements.
// Muted loops without controls are page decoration and are returned apart.
func (d *document) embeds() (out, decoration []*Entry) {
	seen := make(map[string]bool)
	for _, m := range youtubeEmbed.FindAllStringSubmatch(d.text, -1) {
		if id := m[1] + m[2] + m[3]; !seen[id] && id != "videoseries" && id != "live_stream" {
			seen[id] = true
			out = append(out, &Entry{YouTube: id})
		}
	}
	out = append(out, d.widgets(seen)...)
	for _, e := range d.elements(seen) {
		if e.decoration {
			decoration = append(decoration, e)
		} else {
			out = append(out, e)
		}
	}
	return out, decoration
}

var youtubeEmbed = regexp.MustCompile(`(?:youtube(?:-nocookie)?\.com(?:/|%2F)(?:embed|v)(?:/|%2F)([\w-]{11})|<(?:lite-youtube|youtube-video|amp-youtube)\s[^>]*?(?:videoid|video-id)=["']?([\w-]{11})|data-plyr-embed-id=["'](?:https?://(?:youtu\.be/|(?:www\.)?youtube\.com/watch\?v=))?([\w-]{11}))(?:[^\w-]|$)`)

// widgets are players that a script builds from an ID in the page.
var widgets = []struct {
	markup *regexp.Regexp
	media  string
	page   bool
}{
	{regexp.MustCompile(`<mux-(?:player|video)\s[^>]*?playback-id=["']?(\w{20,})`), "https://stream.mux.com/$1.m3u8", false},
	{regexp.MustCompile(`vidyard[^<>]*?\sdata-uuid=["']?([\w-]{20,})`), "https://play.vidyard.com/$1", true},
	{regexp.MustCompile(`\bRumble\(\s*"play"\s*,\s*{[^}]*"video"\s*:\s*"(\w+)"`), "https://rumble.com/embed/$1", true},
	{regexp.MustCompile(`art19-web-player[^<>]*?\sdata-episode-id=["']?([\w-]{36})`), "https://rss.art19.com/episodes/$1.mp3", false},
	{regexp.MustCompile(`<bitmovin-stream\s[^>]*?stream-id=["']?(\w+)`), "https://streams.bitmovin.com/$1/embed", true},
	{regexp.MustCompile(`\bwistia_async_(\w{10})\b`), "https://fast.wistia.com/embed/medias/$1.m3u8", false},
	{regexp.MustCompile(`kaltura\.com/p/(\d+)/(?:[^\s"'<>]*/)?entry_id/(\w+)`), "https://cdnapisec.kaltura.com/p/$1/sp/${1}00/playManifest/entryId/$2/format/applehttp/protocol/https/a.m3u8", false},
}

// widgets finds the players of scripts we know.
func (d *document) widgets(seen map[string]bool) []*Entry {
	var out []*Entry
	for _, w := range widgets {
		for _, m := range w.markup.FindAllStringSubmatchIndex(d.text, 50) {
			u := string(w.markup.ExpandString(nil, w.media, d.text, m))
			if !seen[u] {
				seen[u] = true
				out = append(out, &Entry{sources: []source{{url: u, page: w.page}}})
			}
		}
	}
	return out
}

// elements finds <video> and <audio> tags with a usable source.
func (d *document) elements(seen map[string]bool) []*Entry {
	var out []*Entry
	for _, loc := range mediaTag.FindAllStringSubmatchIndex(d.html, -1) {
		tag, audio := d.html[loc[0]:loc[1]], strings.EqualFold(d.html[loc[2]:loc[3]], "audio")
		inner := ""
		if rest := d.html[loc[1]:]; !strings.HasSuffix(tag, "/>") {
			if end := mediaEnd.FindStringIndex(rest); end != nil {
				inner = rest[:end[0]]
			}
		}
		a := attributes(tag)
		_, loop := a["loop"]
		_, muted := a["muted"]
		_, controls := a["controls"]
		e := &Entry{decoration: loop && muted && !controls}
		for i, t := range append([]string{tag}, sourceTag.FindAllString(inner, -1)...) {
			a := attributes(t)
			u := absolute(d.base, first(a, "src", "data-video-src", "data-src", "data-source", "data-lazy-src"))
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			s := source{url: u, ext: mimeExt(a["type"]), audio: audio, label: first(a, "label", "title", "size")}
			if i > 0 { // on <video> itself this is the size of the player
				s.width, _ = strconv.Atoi(a["width"])
				s.height, _ = strconv.Atoi(first(a, "height", "res", "size"))
			}
			if i == 0 {
				s.label = ""
			}
			e.sources = append(e.sources, s.guessHeight())
		}
		if len(e.sources) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// guessHeight reads the resolution from a label such as "1080p HD".
func (s source) guessHeight() source {
	if s.height == 0 {
		if m := heightText.FindStringSubmatch(s.label); m != nil {
			s.height, _ = strconv.Atoi(strings.TrimRight(m[1], "pP"))
		}
	}
	return s
}

// iframes returns embedded pages: the ones that look like video players, and
// the rest.
func (d *document) iframes() (players, others []*Entry) {
	seen := map[string]bool{d.base.String(): true}
	add := func(tag string) {
		a := attributes(tag)
		u := absolute(d.base, first(a, "src", "data-src", "data-lazy-src", "data-litespeed-src", "data-cookieblock-src", "data-url"))
		if u == "" || seen[u] || junkFrame.MatchString(u) {
			return
		}
		seen[u] = true
		e := &Entry{sources: []source{{url: u, page: true}}}
		_, fullscreen := a["allowfullscreen"]
		if fullscreen || strings.Contains(a["allow"], "fullscreen") || playerFrame.MatchString(u) {
			players = append(players, e)
		} else {
			others = append(others, e)
		}
	}
	for _, tag := range iframeTag.FindAllString(d.html, -1) {
		add(tag)
	}
	for _, tag := range iframeTag.FindAllString(d.text, -1) { // escaped inside JSON or attributes
		add(strings.ReplaceAll(tag, `\"`, `"`))
	}
	for _, m := range lazyPlayer.FindAllStringSubmatch(d.html, 50) { // built on click
		add(`<iframe allowfullscreen src="` + m[1] + `">`)
	}
	for _, m := range knownPlayer.FindAllString(d.text, -1) {
		add(`<iframe allowfullscreen src="` + m + `">`)
	}
	return players, others
}

var (
	junkFrame   = regexp.MustCompile(`(?i)googletagmanager|doubleclick|recaptcha|hcaptcha|google\.com/maps|/maps/embed|facebook\.com/(?:plugins/(?:like|page|share)|tr)|platform\.twitter|addthis|disqus|googlesyndication|adservice|cookiebot|consent|calendly|typeform|hsforms|youtube(?:-nocookie)?\.com`)
	playerFrame = regexp.MustCompile(`(?i)player|embed|video|stream|media|vimeo|wistia|podcast|episode|audio`)
	lazyPlayer  = regexp.MustCompile(`\sdata-[\w-]*(?:src|url|embed|iframe|video|player)[\w-]*=["']((?:https?:)?//[^"'\s<>]+/(?:embed|player)/[^"'\s<>]+)["']`)
	knownPlayer = regexp.MustCompile(`https?://(?:player\.vimeo\.com/video/\d+(?:\?h=\w+)?|(?:cdn|content)\.jw(?:player|platform)\.com/(?:players|manifests|previews|v2/media|videos)/\w{8}|fast\.wistia\.(?:com|net)/embed/(?:iframe|medias)/\w{10}|play\.vidyard\.com/[\w-]{20,}|rumble\.com/embed/[\w.]+|omny\.fm/shows/[^"'\s<>\\]+/embed|(?:iframe\.videodelivery\.net|(?:[\w-]+\.)?cloudflarestream\.com)/[\w.-]{32,}|(?:stream|player)\.mux\.com/\w{20,})`)
)

// sourceKeys are the properties players use for the address of a file.
var sourceKeys = []string{"file", "src", "url", "hls", "dash", "mp4", "hlsUrl", "dashUrl", "contentUrl", "videoUrl", "streamUrl"}

func text(v any) string {
	s, _ := v.(string)
	return s
}

func number(v any) int {
	switch v := v.(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(strings.TrimSuffix(v, "p"))
		return n
	}
	return 0
}

// playerSource reads an item of a player's list of sources.
func (d *document) playerSource(v any) (source, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		m = map[string]any{"file": v}
	}
	for _, k := range sourceKeys {
		u := d.abs(text(m[k]))
		if u == "" {
			continue
		}
		typ := text(m["type"])
		s := source{url: u, ext: mimeExt(typ), width: number(m["width"]), height: number(m["height"]),
			audio: strings.HasPrefix(typ, "audio")}
		if s.ext == "" {
			switch strings.ToLower(typ) {
			case "hls", "m3u8":
				s.ext = "m3u8"
			case "dash", "mpd":
				s.ext = "mpd"
			}
		}
		for _, l := range []string{"label", "quality", "res", "title"} {
			if s.label = text(m[l]); s.label == "" {
				if n := number(m[l]); n > 0 {
					s.label = strconv.Itoa(n)
				}
			}
			if s.label != "" {
				break
			}
		}
		return s.guessHeight(), true
	}
	return source{}, false
}

// playerEntries reads a player configuration: an item with sources, or a
// playlist of them.
func (d *document) playerEntries(v any, depth int) []*Entry {
	if list, ok := v.([]any); ok {
		e := &Entry{}
		var nested []*Entry
		for _, x := range list {
			if m, ok := x.(map[string]any); ok && (m["sources"] != nil || m["source"] != nil) {
				nested = append(nested, d.playerEntries(x, depth+1)...)
			} else if s, ok := d.playerSource(x); ok && looksPlayable(s) {
				e.sources = append(e.sources, s)
			}
		}
		if len(e.sources) > 0 {
			nested = append(nested, e)
		}
		return nested
	}
	m, ok := v.(map[string]any)
	if !ok || depth > 5 {
		return nil
	}
	if p, ok := m["playlist"]; ok {
		if list, ok := p.([]any); ok {
			var out []*Entry
			for _, x := range list {
				out = append(out, d.playerEntries(x, depth+1)...)
			}
			return out
		}
		if x, ok := p.(map[string]any); ok {
			return d.playerEntries(x, depth+1)
		}
		if u := d.abs(text(p)); u != "" {
			return []*Entry{{sources: []source{{url: u, page: true}}}}
		}
	}
	e := &Entry{Title: cleanText(text(m["title"]))}
	if n, ok := m["duration"].(float64); ok && n > 0 && n < 1e6 {
		e.Duration = time.Duration(n * float64(time.Second))
	}
	for _, k := range []string{"sources", "source"} {
		switch list := m[k].(type) {
		case []any:
			for _, x := range list {
				if s, ok := d.playerSource(x); ok && looksPlayable(s) {
					e.sources = append(e.sources, s)
				}
			}
		case map[string]any, string:
			if s, ok := d.playerSource(list); ok && looksPlayable(s) {
				e.sources = append(e.sources, s)
			}
		}
	}
	if len(e.sources) == 0 {
		if s, ok := d.playerSource(m); ok && looksPlayable(s) {
			e.sources = append(e.sources, s)
		}
	}
	if len(e.sources) == 0 {
		return nil
	}
	return []*Entry{e}
}

var otherFile = regexp.MustCompile(`(?i)^(?:swf|png|jpe?g|gif|svg|webp|ico|srt|sbv|sub|vtt|ttml|js|css|json|xml|html?|php|woff2?|ttf|pdf|zip)$`)

// looksPlayable rejects sources that are clearly not media (images, scripts,
// subtitles).
func looksPlayable(s source) bool {
	if s.ext != "" || urlExt(s.url) != "" {
		return true
	}
	u, err := url.Parse(s.url)
	return err == nil && !otherFile.MatchString(strings.TrimPrefix(path.Ext(u.Path), "."))
}

var (
	setupCall  = regexp.MustCompile(`(?:jwplayer\s*\([^)]*\)[^;{]{0,200}?\.\s*(?:setup|load)|videojs[\s\S]{0,400}?\.src|\bflowplayer|new\s+(?:Playerjs|Clappr\.Player|DPlayer|Plyr|bitmovin\.player\.Player)|\.setup)\s*\(\s*(?:[^{\["'()]*,\s*|["'][^"']*["']\s*,\s*)?([{\[])`)
	sourceList = regexp.MustCompile(`["']?\bsources?["']?\s*[:=]\s*([{\[])`)
	fileField  = regexp.MustCompile(`["']?\b(?:file|src|video_?url|stream_?url|hls_?url|hls|dash|mp4|source|content_?url|playback_?url|manifest(?:_?url)?)["']?\s*[:=]\s*(["'][^"'\s<>]+["'])`)
)

func init() { fileField = regexp.MustCompile(`(?i)` + fileField.String()) }

// players finds the configuration of JavaScript players.
func (d *document) players() []*Entry {
	seen := make(map[string]bool)
	collect := func(re *regexp.Regexp) (out []*Entry) {
		for _, loc := range re.FindAllStringSubmatchIndex(d.text, 200) {
			v, ok := parseJS(d.text[loc[2]:])
			if !ok {
				continue
			}
			for _, e := range d.playerEntries(v, 0) {
				if e = e.without(seen); e != nil {
					out = append(out, e)
				}
			}
		}
		return out
	}
	if out := collect(setupCall); len(out) > 0 {
		return out
	}
	if out := collect(sourceList); len(out) > 0 {
		return out
	}
	return nil
}

// fileFields finds properties like file: "x.mp4" anywhere in the page. They
// carry no title, so linked data goes first.
func (d *document) fileFields() []*Entry {
	seen := make(map[string]bool)
	var out []*Entry
	for _, m := range fileField.FindAllStringSubmatch(d.text, 500) {
		u := d.abs(strings.Trim(m[1], `"'`))
		if u == "" || urlExt(u) == "" || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, &Entry{sources: []source{{url: u}}})
	}
	return groupQualities(out)
}

// without drops the sources already seen, and returns nil if none is left.
func (e *Entry) without(seen map[string]bool) *Entry {
	var keep []source
	for _, s := range e.sources {
		if !seen[s.url] {
			seen[s.url] = true
			keep = append(keep, s)
		}
	}
	if e.sources = keep; len(keep) == 0 {
		return nil
	}
	return e
}

var ldScript = regexp.MustCompile(`(?is)<script[^>]+application/ld\+json[^>]*>(.*?)</script>`)

// linkedData finds schema.org VideoObject and AudioObject entries: the ones
// with a file, and the ones that only name a player page.
func (d *document) linkedData() (files, pages []*Entry) {
	seen := make(map[string]bool)
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 12 {
			return
		}
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				walk(x, depth+1)
			}
		case map[string]any:
			typ := text(v["@type"])
			if list, ok := v["@type"].([]any); ok && len(list) > 0 {
				typ = text(list[0])
			}
			if typ == "VideoObject" || typ == "AudioObject" {
				e := &Entry{Title: cleanText(text(v["name"])), Duration: parseISODuration(text(v["duration"]))}
				if a, ok := v["author"].(map[string]any); ok {
					e.Author = cleanText(text(a["name"]))
				} else {
					e.Author = cleanText(text(v["author"]))
				}
				if u := d.abs(text(v["contentUrl"])); u != "" && !seen[u] {
					seen[u] = true
					s := source{url: u, ext: mimeExt(text(v["encodingFormat"])), audio: typ == "AudioObject"}
					if n := number(v["height"]); n > 0 {
						s.width, s.height = number(v["width"]), n
					}
					e.sources = []source{s}
					files = append(files, e)
				}
				if u := d.abs(text(v["embedUrl"])); u != "" && !seen[u] {
					e := &Entry{Title: e.Title, Author: e.Author, Duration: e.Duration}
					seen[u] = true
					e.sources = []source{{url: u, page: true}}
					pages = append(pages, e)
				}
			}
			for _, x := range v {
				walk(x, depth+1)
			}
		}
	}
	for _, m := range ldScript.FindAllStringSubmatch(d.html, -1) {
		if v, ok := parseJS(strings.TrimSpace(m[1])); ok {
			walk(v, 0)
		}
	}
	return files, pages
}

// cards reads the media named by Open Graph and Twitter card tags.
func (d *document) cards(meta map[string][]string) (files, pages []*Entry) {
	e := &Entry{}
	seen := make(map[string]bool)
	html := len(meta["og:video:type"]) > 0 && strings.HasPrefix(meta["og:video:type"][0], "text/html")
	for _, k := range []string{"twitter:player:stream", "og:video:secure_url", "og:video:url", "og:video", "og:audio:secure_url", "og:audio:url", "og:audio"} {
		for _, v := range meta[k] {
			u := absolute(d.base, v)
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			if urlExt(u) == "" && (html || !strings.HasPrefix(k, "twitter")) {
				pages = append(pages, &Entry{sources: []source{{url: u, page: true}}})
				continue
			}
			e.sources = append(e.sources, source{url: u, audio: strings.HasPrefix(k, "og:audio")})
		}
	}
	if len(e.sources) > 0 {
		files = []*Entry{e}
	}
	for _, v := range meta["twitter:player"] {
		if u := absolute(d.base, v); u != "" && !seen[u] {
			pages = append(pages, &Entry{sources: []source{{url: u, page: true}}})
		}
	}
	return files, pages
}

// refresh returns the target of a meta refresh redirect.
func (d *document) refresh(meta map[string][]string, header string) string {
	for _, v := range append(meta["refresh"], header) {
		if m := refreshURL.FindStringSubmatch(v); m != nil {
			if u := d.abs(m[1]); u != d.base.String() {
				return u
			}
		}
	}
	return ""
}

var (
	anyURL = regexp.MustCompile(`https?://[^\s"'<>\\(){}|]+`)
	// Quality marks in file names.
	qualityWord = regexp.MustCompile(`(?i)(?:\.\w{3,4})?[-_.](?:high|low|medium|mobile|hd|sd|hq|lq)\b`)
	qualityNum  = regexp.MustCompile(`(?:144|180|240|270|288|360|396|404|432|480|504|540|576|720|900|1080|1440|2160|4320)p?|\b\d{3,4}p`)
)

// loose finds media addresses anywhere in the page, the last resort. If
// there are manifests only they count: files next to them are usually
// previews or ads.
func (d *document) loose() []*Entry {
	seen := make(map[string]bool)
	var manifests, files []*Entry
	for _, u := range anyURL.FindAllString(d.text, 20_000) {
		if urlExt(u) == "" {
			continue
		}
		if u = d.abs(u); u == "" || seen[u] {
			continue
		}
		seen[u] = true
		e := &Entry{sources: []source{{url: u}}}
		if x := urlExt(u); x == "m3u8" || x == "mpd" {
			manifests = append(manifests, e)
		} else if x != "" {
			files = append(files, e)
		}
	}
	if len(manifests) > 0 {
		// Usually the same video on several CDNs or in both protocols.
		e := manifests[0]
		e.anyOne = true
		for _, x := range manifests[1:min(len(manifests), 8)] {
			e.sources = append(e.sources, x.sources...)
		}
		return []*Entry{e}
	}
	return groupQualities(files)
}

// groupQualities joins files whose names differ only in a resolution, like
// clip-720p.mp4 and clip-1080p.mp4, into one entry.
func groupQualities(list []*Entry) []*Entry {
	byKey := make(map[string]*Entry)
	var out []*Entry
	for _, e := range list {
		s := e.sources[0]
		name, _, _ := strings.Cut(s.url, "?")
		s.label = qualityNum.FindString(path.Base(name))
		s = s.guessHeight()
		key := name
		if s.height > 0 || qualityWord.MatchString(name) {
			key = qualityNum.ReplaceAllString(qualityWord.ReplaceAllString(strings.TrimSuffix(name, path.Ext(name)), "#"), "#")
		}
		if e.sources[0] = s; byKey[key] != nil {
			byKey[key].sources = append(byKey[key].sources, s)
			continue
		}
		byKey[key] = e
		out = append(out, e)
	}
	return out
}
