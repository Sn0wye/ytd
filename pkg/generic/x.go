package generic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var xPost = regexp.MustCompile(`^https?://(?:(?:www|m|mobile)\.)?(?:x|twitter)\.com/(?:i/web|[^/?#]+)/status(?:es)?/(\d+)(?:/(?:video|photo)/(\d+))?|^https?://platform\.(?:x|twitter)\.com/embed/Tweet\.html\?(?:.*&)?id=(\d+)`)

// xLive matches live videos and live audio, which can be downloaded once they
// are over if the host kept a recording.
var xLive = regexp.MustCompile(`^https?://(?:(?:www|m|mobile)\.)?(?:x|twitter)\.com/i/(broadcasts|spaces)/(\w+)`)

const (
	// xBearer identifies X's web app, not a person. It is the same for
	// every visitor and has not changed in years.
	xBearer = "AAAAAAAAAAAAAAAAAAAAANRILgAAAAAAnNwIzUejRCOuH5E6I8xnZz4puTs%3D1Zv7ttfk8LF81IUq16cHjhLTvJu4FA33AGWWjCpTnA"
	// The web app's queries for one post, broadcast and space. If X retires
	// one, look for its successor in yt_dlp/extractor/twitter.py.
	xPostQuery      = "2ICDjqPd81tulZcYrtpTuQ/TweetResultByRestId"
	xBroadcastQuery = "0THBwNgta8LrS-cno61adw/BroadcastQuery"
	xSpaceQuery     = "zm3JmUpYWDXIUsf_33-ZrA/AudioSpaceById"
	xFeatures       = `{"creator_subscriptions_tweet_preview_api_enabled":true,"longform_notetweets_consumption_enabled":true,"tweet_with_visibility_results_prefer_gql_limited_actions_policy_enabled":true}`
)

var (
	xAPI = "https://api.x.com"
	xWeb = "https://x.com"
)

type xResult struct {
	Result *xTweet `json:"result"`
}

// xTweet has the fields of a post that matter here.
type xTweet struct {
	Reason    string  `json:"reason"` // why it is unavailable
	Tweet     *xTweet `json:"tweet"`  // set when wrapped with visibility notes
	Tombstone struct {
		Text struct {
			Text string `json:"text"`
		} `json:"text"`
	} `json:"tombstone"`
	Core struct {
		User struct {
			Result struct {
				Legacy struct {
					Name string `json:"name"`
				} `json:"legacy"`
			} `json:"result"`
		} `json:"user_results"`
	} `json:"core"`
	Legacy struct {
		Text     string  `json:"full_text"`
		Retweet  xResult `json:"retweeted_status_result"`
		Entities struct {
			URLs []struct {
				Expanded string `json:"expanded_url"`
			} `json:"urls"`
		} `json:"entities"`
		Extended struct {
			Media []xMedia `json:"media"`
		} `json:"extended_entities"`
	} `json:"legacy"`
	Quoted xResult `json:"quoted_status_result"`
	Card   struct {
		Legacy struct {
			Name   string `json:"name"`
			Values []struct {
				Key   string `json:"key"`
				Value struct {
					String string `json:"string_value"`
				} `json:"value"`
			} `json:"binding_values"`
		} `json:"legacy"`
	} `json:"card"`
}

type xMedia struct {
	Type  string `json:"type"` // photo, video or animated_gif
	Video struct {
		Millis   int64      `json:"duration_millis"`
		Variants []xVariant `json:"variants"`
	} `json:"video_info"`
}

type xVariant struct {
	Bitrate int    `json:"bitrate"`
	Type    string `json:"content_type"`
	URL     string `json:"url"`
}

// xGuest returns the headers X's API wants from a visitor who is not logged
// in.
func (c *Client) xGuest(ctx context.Context) (map[string]string, error) {
	headers := map[string]string{"Authorization": "Bearer " + xBearer}
	var guest struct {
		Token string `json:"guest_token"`
	}
	err := c.api(ctx, "POST", xAPI+"/1.1/guest/activate.json", headers, &guest)
	headers["X-Guest-Token"] = guest.Token
	return headers, err
}

func (c *Client) xGraph(ctx context.Context, headers map[string]string, query, variables, features string, out any) error {
	q := url.Values{"variables": {variables}, "features": {features}}
	return c.api(ctx, "GET", xWeb+"/i/api/graphql/"+query+"?"+q.Encode(), headers, out)
}

// x finds the videos of a post on X (Twitter), asking the API its web app
// uses for visitors who are not logged in.
func (c *Client) x(ctx context.Context, m []string, depth int) (*Page, error) {
	id, index := m[1]+m[3], m[2]
	headers, err := c.xGuest(ctx)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Data struct {
			Tweet xResult `json:"tweetResult"`
		} `json:"data"`
	}
	variables := fmt.Sprintf(`{"tweetId":%q,"withCommunity":false,"includePromotedContent":false,"withVoice":false}`, id)
	if err := c.xGraph(ctx, headers, xPostQuery, variables, xFeatures, &answer); err != nil {
		return nil, err
	}
	t := answer.Data.Tweet.Result
	if t == nil {
		return nil, errors.New("there is no post at this address")
	}
	if t.Tweet != nil {
		t = t.Tweet
	}
	switch text := t.Tombstone.Text.Text; {
	case text != "":
		return nil, fmt.Errorf("X does not show this post: %s", strings.TrimSuffix(text, " Learn more"))
	case strings.HasPrefix(t.Reason, "Nsfw"):
		return nil, errors.New("X only shows this post to people who are logged in, because of its age limit")
	case t.Reason != "":
		return nil, fmt.Errorf("X does not show this post (%s)", strings.ToLower(t.Reason))
	}
	if t.Legacy.Retweet.Result != nil {
		t = t.Legacy.Retweet.Result
	}
	return c.tweet(ctx, t, index, depth)
}

func (c *Client) tweet(ctx context.Context, t *xTweet, index string, depth int) (*Page, error) {
	author := t.Core.User.Result.Legacy.Name
	title := postTitle(html.UnescapeString(t.Legacy.Text), author)

	media := t.Legacy.Extended.Media
	if n, _ := strconv.Atoi(index); n > 0 && n <= len(media) && media[n-1].Type != "photo" {
		media = media[n-1 : n] // the address points at one of them
	}
	card := make(map[string]string)
	for _, v := range t.Card.Legacy.Values {
		card[v.Key] = v.Value.String
	}
	var unified struct { // an ad or a post with buttons
		Media map[string]xMedia `json:"media_entities"`
	}
	if s := card["unified_card"]; s != "" && json.Unmarshal([]byte(s), &unified) == nil {
		for _, x := range unified.Media {
			media = append(media, x)
		}
	}

	stream := card["amplify_url_vmap"]
	if stream == "" {
		stream = card["player_stream_url"]
	}
	if strings.HasSuffix(stream, ".vmap") { // polls and old ads
		body, _, err := c.get(ctx, stream, "")
		if err != nil {
			return nil, err
		}
		media = append(media, parseVMAP(body))
		stream = ""
	}

	entries := xEntries(media, author)
	var quoted []*Entry
	if q := t.Quoted.Result; q != nil && index == "" {
		if q.Tweet != nil {
			q = q.Tweet
		}
		quoted = xEntries(q.Legacy.Extended.Media, author)
	}
	if len(entries) > 0 {
		return post(title, append(entries, quoted...))
	}

	// A post without a video of its own may link to one. A link shown as a
	// player comes before a quoted video, and any other link after it.
	links := []string{card["broadcast_url"], stream, card["player_url"]}
	if strings.HasSuffix(t.Card.Legacy.Name, ":audiospace") {
		links = append(links, "https://x.com/i/spaces/"+card["id"])
	}
	if len(quoted) == 0 {
		for _, u := range t.Legacy.Entities.URLs {
			links = append(links, u.Expanded)
		}
	}
	for _, u := range links {
		if u == "" || depth >= maxDepth || xPost.MatchString(u) {
			continue
		}
		if page, err := c.visit(ctx, u, "", depth+1); err == nil && len(quoted) > 0 {
			if len(page.Entries) == 1 && page.Entries[0].Title == "" {
				page.Entries[0].Title = page.Title
			}
			return &Page{Title: title, Entries: append(page.Entries, name(title+" quoted", quoted)...)}, nil
		} else if err == nil || len(quoted) == 0 && xLive.MatchString(u) {
			return page, err
		} else if len(quoted) > 0 {
			title += " quoted" // not the video the post is about
		}
	}
	return post(title, quoted)
}

func xEntries(media []xMedia, author string) (entries []*Entry) {
	for _, x := range media {
		if e := x.entry(author); e != nil {
			entries = append(entries, e)
		}
	}
	return entries
}

var sizeInPath = regexp.MustCompile(`/(\d+)x(\d+)/`)

// entry returns the video, or nil for a photo.
func (x *xMedia) entry(author string) *Entry {
	e := &Entry{Author: author, Duration: time.Duration(x.Video.Millis) * time.Millisecond}
	for _, v := range x.Video.Variants {
		if v.Type != "video/mp4" {
			continue
		}
		f := Format{Ext: "mp4", HasVideo: true, HasAudio: x.Type != "animated_gif", Bitrate: v.Bitrate}
		if m := sizeInPath.FindStringSubmatch(v.URL); m != nil {
			f.Width, _ = strconv.Atoi(m[1])
			f.Height, _ = strconv.Atoi(m[2])
		}
		e.candidates = append(e.candidates, candidate{f, []string{v.URL}})
	}
	if len(e.candidates) > 0 {
		return e
	}
	for _, v := range x.Video.Variants { // the same qualities as a stream
		e.sources = append(e.sources, source{url: v.URL})
	}
	if len(e.sources) == 0 {
		return nil
	}
	return e
}

var (
	vmapVariant = regexp.MustCompile(`<tw:videoVariant\s[^>]*>`)
	vmapField   = regexp.MustCompile(`(\w+)="([^"]*)"`)
)

// parseVMAP reads the ad playlist format X keeps the video of some cards in.
func parseVMAP(body string) (x xMedia) {
	for _, tag := range vmapVariant.FindAllString(body, -1) {
		var v xVariant
		for _, f := range vmapField.FindAllStringSubmatch(tag, -1) {
			switch f[1] {
			case "url":
				v.URL, _ = url.QueryUnescape(f[2])
			case "content_type":
				v.Type = f[2]
			case "bit_rate":
				v.Bitrate, _ = strconv.Atoi(f[2])
			}
		}
		x.Video.Variants = append(x.Video.Variants, v)
	}
	return x
}

// xRecording has the fields of a broadcast or a space that matter here. The
// two name some of them differently.
type xRecording struct {
	State    string `json:"state"`
	MediaKey string `json:"media_key"`
	Status   string `json:"status"` // title of a broadcast
	Title    string `json:"title"`  // title of a space
	Kept     bool   `json:"available_for_replay"`
	KeptToo  bool   `json:"is_space_available_for_replay"`
	User     xUser  `json:"user_results"`
	Creator  xUser  `json:"creator_results"`
}

type xUser struct {
	Result struct {
		Core struct {
			Name string `json:"name"`
		} `json:"core"`
	} `json:"result"`
}

// xReplay finds the recording of a broadcast (video) or a space (audio).
func (c *Client) xReplay(ctx context.Context, m []string, _ int) (*Page, error) {
	headers, err := c.xGuest(ctx)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Data struct {
			Broadcast *xRecording `json:"broadcast"`
			Space     struct {
				Metadata *xRecording `json:"metadata"`
			} `json:"audioSpace"`
		} `json:"data"`
	}
	if m[1] == "broadcasts" {
		err = c.xGraph(ctx, headers, xBroadcastQuery, fmt.Sprintf(`{"id":%q}`, m[2]), "{}", &answer)
	} else {
		err = c.xGraph(ctx, headers, xSpaceQuery, fmt.Sprintf(`{"id":%q,"isMetatagsQuery":true,"withReplays":true,"withListeners":false}`, m[2]), "{}", &answer)
	}
	if err != nil {
		return nil, err
	}
	r := answer.Data.Broadcast
	if r == nil {
		r = answer.Data.Space.Metadata
	}
	if r == nil {
		return nil, errors.New("X has nothing at this address; the recording may have been removed")
	}
	switch state := strings.ToLower(strings.ReplaceAll(r.State, "_", "")); {
	case state == "running":
		return nil, ErrLive
	case state == "notstarted" || state == "prepublished":
		return nil, errors.New("this has not started yet")
	case !r.Kept && !r.KeptToo:
		return nil, errors.New("this is over, and no recording of it was kept")
	}
	var live struct {
		Source struct {
			Location string `json:"location"`
		} `json:"source"`
	}
	if err := c.api(ctx, "GET", xAPI+"/1.1/live_video_stream/status/"+url.PathEscape(r.MediaKey), headers, &live); err != nil {
		return nil, err
	}
	stream := live.Source.Location
	switch {
	case stream == "":
		return nil, errors.New("X did not say where the recording is")
	case strings.Contains(stream, "/geoblocked/"):
		return nil, errors.New("X says this recording is not available from your location")
	}
	author := r.User.Result.Core.Name + r.Creator.Result.Core.Name
	e := &Entry{Author: author, sources: []source{{url: stream}}}
	return post(postTitle(html.UnescapeString(r.Status+r.Title), author), []*Entry{e})
}
