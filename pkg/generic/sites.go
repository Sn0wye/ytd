package generic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// profile matches account pages. They only list posts for people who are
// logged in, or through signed requests.
var profile = regexp.MustCompile(`^https?://(?:(?:www|m|mobile)\.)?(?:(?:x|twitter|instagram)\.com/\w[\w.]*|tiktok\.com/@[\w.-]+)/?(?:[?#].*)?$`)

var errProfile = errors.New("this is a profile, and only single posts can be downloaded; give the address of a post")

// site finds the media of a post on the sites whose pages do not say where
// the video is in a way the generic search understands, so each has code of
// its own. handled is false if the address is not one of theirs.
func (c *Client) site(ctx context.Context, rawURL string, depth int) (page *Page, handled bool, err error) {
	for _, s := range []struct {
		post *regexp.Regexp // its groups go to find
		find func(ctx context.Context, post []string, depth int) (*Page, error)
	}{{xPost, c.x}, {xLive, c.xReplay}, {tiktokPost, c.tiktok}, {instagramPost, c.instagram}} {
		if m := s.post.FindStringSubmatch(rawURL); m != nil {
			page, err = s.find(ctx, m, depth)
			return page, true, err
		}
	}
	if profile.MatchString(rawURL) {
		return nil, true, errProfile
	}
	return nil, false, nil
}

// api requests rawURL and decodes the JSON it answers.
func (c *Client) api(ctx context.Context, method, rawURL string, headers map[string]string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	req, err := c.request(ctx, rawURL, "")
	if err != nil {
		return err
	}
	req.Method = method
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.do(req)
	if err != nil {
		return plainError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Code: resp.StatusCode, URL: rawURL}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPage)).Decode(out); err != nil {
		return fmt.Errorf("unexpected answer from %s: %w", req.URL.Host, err)
	}
	return nil
}

// jsonAfter decodes the first value that follows key in a page and is not
// null. It saves naming everything the page wraps around that value.
func jsonAfter(body, key string, out any) bool {
	for {
		_, rest, ok := strings.Cut(body, `"`+key+`":`)
		if !ok {
			return false
		}
		if body = rest; strings.HasPrefix(strings.TrimSpace(rest), "null") {
			continue
		}
		return json.NewDecoder(strings.NewReader(rest)).Decode(out) == nil
	}
}

// candidate is a format as an API describes it, with the addresses it can
// be fetched from.
type candidate struct {
	Format
	urls []string
}

// pick checks candidates and returns those that work, with their sizes.
func (c *Client) pick(ctx context.Context, list []candidate, referer string) (*Media, error) {
	formats := make([]*Format, len(list))
	errs := make([]error, len(list))
	var wg sync.WaitGroup
	for i, x := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, u := range x.urls {
				size, ext, final, err := c.probe(ctx, u, referer)
				if err != nil {
					errs[i] = err
					continue
				}
				f := x.Format
				f.File, f.Size, f.Referer = final, size, referer
				if ext != "" {
					f.Ext = ext
				}
				formats[i] = &f
				return
			}
		}()
	}
	wg.Wait()
	m := &Media{}
	for _, f := range formats {
		if f != nil {
			m.Formats = append(m.Formats, *f)
		}
	}
	if len(m.Formats) > 0 {
		return m, nil
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return nil, ErrNoMedia
}

const maxTitle = 72

var link = regexp.MustCompile(`https?://\S+`)

// postTitle makes a title out of the text of a post, which has none: its
// start, on one line and without links.
func postTitle(text, author string) string {
	text = strings.Join(strings.Fields(link.ReplaceAllString(text, "")), " ")
	if r := []rune(text); len(r) > maxTitle {
		text = string(r[:maxTitle])
		if i := strings.LastIndexByte(text, ' '); i > maxTitle/2 {
			text = text[:i]
		}
	}
	if text == "" && author != "" {
		return "Video by " + author
	}
	return text
}

// post makes a page out of the videos of one post.
func post(title string, entries []*Entry) (*Page, error) {
	if len(entries) == 0 {
		return nil, errors.New("there is no video in this post")
	}
	return &Page{Title: title, Entries: name(title, entries)}, nil
}

// name titles the videos of one post. Several share its title, so they are
// numbered.
func name(title string, entries []*Entry) []*Entry {
	for i, e := range entries {
		if e.Title = title; len(entries) > 1 {
			e.Title = fmt.Sprintf("%s %d", title, i+1)
		}
	}
	return entries
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}
