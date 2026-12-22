package generic

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

var instagramPost = regexp.MustCompile(`^https?://(?:www\.)?instagram\.com/(?:[^/?#]+/)?(?:p|tv|reels?)/([\w-]{5,})(?:[/?#]|$)`)

var instagramWeb = "https://www.instagram.com"

type instagramItem struct {
	Caption struct {
		Text string `json:"text"`
	} `json:"caption"`
	User struct {
		Username string `json:"username"`
	} `json:"user"`
	instagramMedia
	Carousel []instagramMedia `json:"carousel_media"`
}

type instagramMedia struct {
	Width    int    `json:"original_width"`
	Height   int    `json:"original_height"`
	Manifest string `json:"video_dash_manifest"`
	Versions []struct {
		URL string `json:"url"`
	} `json:"video_versions"`
}

// instagram finds the videos of a public Instagram post in the data its page
// carries.
func (c *Client) instagram(ctx context.Context, m []string, _ int) (*Page, error) {
	if m[1] == "audio" { // reels/audio/ID lists the reels that use a sound
		return nil, errProfile
	}
	body, final, err := c.get(ctx, instagramWeb+"/p/"+m[1]+"/", "")
	if err != nil {
		return nil, err
	}
	if final.Path == "/" || strings.HasPrefix(final.Path, "/accounts/login") {
		return nil, errors.New("Instagram asks for a login: it limits how many posts can be seen without one, so try again later")
	}
	var item instagramItem
	if !jsonAfter(body, "if_not_gated_logged_out", &item) {
		return nil, errors.New("Instagram only shows this post to people who are logged in, or it does not exist")
	}
	parts := item.Carousel
	if len(parts) == 0 {
		parts = []instagramMedia{item.instagramMedia}
	}
	var entries []*Entry
	for _, p := range parts {
		if e := p.entry(); e != nil {
			e.Author, e.referer = item.User.Username, instagramWeb+"/"
			entries = append(entries, e)
		}
	}
	return post(postTitle(item.Caption.Text, item.User.Username), entries)
}

// entry returns the video, or nil for a photo.
func (p *instagramMedia) entry() *Entry {
	// The manifest has every quality. The plain file is one of the lower.
	if p.Manifest != "" {
		formats, duration, err := parseMPD(p.Manifest, mustURL(instagramWeb), instagramWeb+"/")
		if err == nil && len(formats) > 0 {
			return &Entry{media: &Media{Formats: formats, Duration: duration}}
		}
	}
	if len(p.Versions) == 0 {
		return nil
	}
	f := Format{Ext: "mp4", HasVideo: true, HasAudio: true, Width: p.Width, Height: p.Height}
	return &Entry{candidates: []candidate{{f, []string{p.Versions[0].URL}}}}
}
