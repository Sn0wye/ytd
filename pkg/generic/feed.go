package generic

import (
	"encoding/xml"
	"html"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// unmarshalXML is xml.Unmarshal that tolerates sloppy feeds and any declared
// charset (the ASCII parts, such as URLs, read the same in all of them).
func unmarshalXML(text string, v any) error {
	d := xml.NewDecoder(strings.NewReader(text))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	return d.Decode(v)
}

// xmlRoot returns the name of the document element, lower-cased, or "" for
// anything that is not XML (including XHTML pages).
func xmlRoot(text string) string {
	d := xml.NewDecoder(strings.NewReader(strings.TrimPrefix(text, "\ufeff")))
	d.Strict = false
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	for {
		t, err := d.Token()
		if err != nil {
			return ""
		}
		if e, ok := t.(xml.StartElement); ok {
			return strings.ToLower(e.Name.Local)
		}
	}
}

// parseFeed reads the episodes of an RSS feed.
func parseFeed(text string, base *url.URL) *Page {
	var rss struct {
		Channel struct {
			Title string `xml:"title"`
			Items []struct {
				Title     string   `xml:"title"`
				Links     []string `xml:"link"`
				Duration  string   `xml:"duration"`
				Author    string   `xml:"author"`
				Enclosure []struct {
					URL    string `xml:"url,attr"`
					Type   string `xml:"type,attr"`
					Length string `xml:"length,attr"`
				} `xml:"enclosure"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if unmarshalXML(text, &rss) != nil {
		return nil
	}
	page := &Page{Title: cleanText(rss.Channel.Title)}
	for _, it := range rss.Channel.Items {
		e := &Entry{Title: cleanText(it.Title), Author: page.Title, Duration: parseClock(it.Duration)}
		for _, enc := range it.Enclosure {
			if u := absolute(base, enc.URL); u != "" && !strings.HasPrefix(enc.Type, "image/") {
				e.sources = append(e.sources, source{url: u, ext: mimeExt(enc.Type), audio: strings.HasPrefix(enc.Type, "audio/")})
				break
			}
		}
		if len(e.sources) == 0 { // a feed of articles: look for media in each
			for _, l := range it.Links {
				if u := absolute(base, l); u != "" {
					e.sources = append(e.sources, source{url: u, page: true})
					break
				}
			}
		}
		if len(e.sources) > 0 {
			page.Entries = append(page.Entries, e)
		}
	}
	return page
}

// parseXSPF reads an XSPF playlist.
func parseXSPF(text string, base *url.URL) *Page {
	var x struct {
		Title  string `xml:"title"`
		Tracks []struct {
			Title    string   `xml:"title"`
			Creator  string   `xml:"creator"`
			Location []string `xml:"location"`
			Duration int64    `xml:"duration"`
		} `xml:"trackList>track"`
	}
	if unmarshalXML(text, &x) != nil {
		return nil
	}
	page := &Page{Title: cleanText(x.Title)}
	for _, t := range x.Tracks {
		e := &Entry{Title: cleanText(t.Title), Author: cleanText(t.Creator), Duration: time.Duration(t.Duration) * time.Millisecond}
		for _, l := range t.Location {
			if u := absolute(base, l); u != "" {
				e.sources = append(e.sources, source{url: u})
			}
		}
		if len(e.sources) > 0 {
			page.Entries = append(page.Entries, e)
		}
	}
	return page
}

// parseClock reads "1:02:03", "62:03" or a number of seconds.
func parseClock(s string) time.Duration {
	var secs float64
	for _, part := range strings.Split(strings.TrimSpace(s), ":") {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil || v < 0 || v > 1e7 {
			return 0
		}
		secs = secs*60 + v
	}
	return time.Duration(secs * float64(time.Second))
}

// cleanText decodes entities and collapses white space. Text in a legacy
// charset is read as Latin-1, by far the most common one.
func cleanText(s string) string {
	s = strings.Join(strings.Fields(html.UnescapeString(s)), " ")
	if strings.ToValidUTF8(s, "") == s {
		return s
	}
	r := make([]rune, 0, len(s))
	for i := range len(s) {
		r = append(r, rune(s[i]))
	}
	return string(r)
}
