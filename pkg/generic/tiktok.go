package generic

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var tiktokPost = regexp.MustCompile(`^https?://(?:(?:www|m)\.)?tiktokv?\.com/(?:(?:@[^/?#]*|share)/(?:video|photo)|embed(?:/v\d)?|player/v1|v)/(\d+)`)

var tiktokWeb = "https://www.tiktok.com"

type tiktokItem struct {
	Desc       string `json:"desc"`
	Classified bool   `json:"isContentClassified"`
	Author     struct {
		ID string `json:"uniqueId"`
	} `json:"author"`
	Video struct {
		Duration int    `json:"duration"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		PlayAddr string `json:"playAddr"`
		Bitrates []struct {
			Bitrate int    `json:"Bitrate"`
			Codec   string `json:"CodecType"`
			Addr    struct {
				Width  int      `json:"Width"`
				Height int      `json:"Height"`
				URLs   []string `json:"UrlList"`
			} `json:"PlayAddr"`
		} `json:"bitrateInfo"`
	} `json:"video"`
	Images *struct{} `json:"imagePost"`
	Music  struct {
		URL      string `json:"playUrl"`
		Duration int    `json:"duration"`
	} `json:"music"`
}

// tiktok finds the video of a TikTok post in the data its page carries.
func (c *Client) tiktok(ctx context.Context, m []string, _ int) (*Page, error) {
	address := tiktokWeb + "/@/video/" + m[1]
	body, _, err := c.get(ctx, address, "")
	if err != nil {
		return nil, err
	}
	if m := waitPage.FindStringSubmatch(body); m != nil {
		cookies, err := solveWait(body, m[1])
		if err != nil {
			return nil, err
		}
		u := mustURL(tiktokWeb)
		c.http.Jar.SetCookies(u, cookies)
		body, _, err = c.get(ctx, address, "")
		for _, k := range cookies { // good for one page only
			k.MaxAge = -1
		}
		c.http.Jar.SetCookies(u, cookies)
		if err != nil {
			return nil, err
		}
	}

	var detail struct {
		Status int `json:"statusCode"`
		Info   struct {
			Item *tiktokItem `json:"itemStruct"`
		} `json:"itemInfo"`
	}
	if !jsonAfter(body, "webapp.video-detail", &detail) {
		return nil, errors.New("TikTok did not send the post; try again in a while")
	}
	switch detail.Status {
	case 0:
	case 10204:
		return nil, errors.New("TikTok says this post is not available from your location")
	case 10216, 10222:
		return nil, errors.New("this post is private")
	default:
		return nil, fmt.Errorf("this post is not available (TikTok status %d)", detail.Status)
	}
	item := detail.Info.Item
	if item == nil {
		return nil, ErrNoMedia
	}
	e := item.entry()
	if e == nil && item.Classified {
		return nil, errors.New("TikTok only shows this post to people who are logged in")
	}
	if e == nil {
		return post("", nil)
	}
	e.referer = tiktokWeb + "/"
	return post(postTitle(item.Desc, item.Author.ID), []*Entry{e})
}

func (t *tiktokItem) entry() *Entry {
	e := &Entry{Author: t.Author.ID, Duration: time.Duration(t.Video.Duration) * time.Second}
	if t.Images != nil { // photos with music: only the music is media
		if t.Music.URL == "" {
			return nil
		}
		e.Duration = time.Duration(t.Music.Duration) * time.Second
		e.candidates = []candidate{{Format{Ext: "m4a", HasAudio: true}, []string{t.Music.URL}}}
		return e
	}
	for _, b := range t.Video.Bitrates {
		f := Format{Ext: "mp4", HasVideo: true, HasAudio: true, AudioCodec: "aac", Width: b.Addr.Width, Height: b.Addr.Height, Bitrate: b.Bitrate}
		switch {
		case strings.HasPrefix(b.Codec, "h264"):
			f.VideoCodec = "h264"
		case strings.HasPrefix(b.Codec, "h265"), strings.HasPrefix(b.Codec, "bytevc1"):
			f.VideoCodec = "hevc"
		default:
			continue // bytevc2, which only TikTok's app can play
		}
		var urls []string
		for _, u := range b.Addr.URLs {
			// The first address of some HEVC formats has no sound.
			if !strings.Contains(u, "/media-video-hvc1/") {
				urls = append(urls, u)
			}
		}
		if len(urls) > 0 {
			e.candidates = append(e.candidates, candidate{f, urls})
		}
	}
	if len(e.candidates) == 0 && t.Video.PlayAddr != "" {
		f := Format{Ext: "mp4", HasVideo: true, HasAudio: true, Width: t.Video.Width, Height: t.Video.Height}
		e.candidates = []candidate{{f, []string{t.Video.PlayAddr}}}
	}
	if len(e.candidates) == 0 {
		return nil
	}
	return e
}

// TikTok answers a new visitor with a page that says "Please wait..." while
// a script looks for the number that, after a given prefix, has a given
// SHA-256 hash. The page loads once that number is in a cookie.
var (
	waitPage   = regexp.MustCompile(`<p id="cs" class="([^"]+)"`)
	waitCookie = regexp.MustCompile(`<p id="wci" class="([^"]+)"`)
	waitExtra  = regexp.MustCompile(`(?s)<p id="rci" class="([^"]+)".*?<p id="rs" class="([^"]+)"`)
)

const maxWait = 1_000_000 // numbers tried, as many as TikTok's script

func solveWait(body, challenge string) ([]*http.Cookie, error) {
	failed := errors.New("TikTok's wait page has changed, so ytd cannot get past it")
	name := waitCookie.FindStringSubmatch(body)
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(challenge, "="))
	if err != nil || name == nil {
		return nil, failed
	}
	var data map[string]json.RawMessage
	var v struct {
		Prefix []byte `json:"a"`
		Hash   []byte `json:"c"`
	}
	if json.Unmarshal(raw, &data) != nil || json.Unmarshal(data["v"], &v) != nil || len(v.Hash) != sha256.Size {
		return nil, failed
	}
	for i := 0; i <= maxWait; i++ {
		b := strconv.AppendInt(v.Prefix[:len(v.Prefix):len(v.Prefix)], int64(i), 10)
		if sha256.Sum256(b) != [sha256.Size]byte(v.Hash) {
			continue
		}
		data["d"], _ = json.Marshal(b[len(v.Prefix):]) // base64, like the rest
		solved, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		cookies := []*http.Cookie{{Name: name[1], Value: base64.StdEncoding.EncodeToString(solved), Path: "/"}}
		if m := waitExtra.FindStringSubmatch(body); m != nil {
			cookies = append(cookies, &http.Cookie{Name: m[1], Value: m[2], Path: "/"})
		}
		return cookies, nil
	}
	return nil, failed
}
