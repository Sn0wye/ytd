package generic

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// posts serves the three sites from one server: handle gets every request
// that is not for a media file.
func posts(t *testing.T, handle http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".mp4") {
			if strings.Contains(r.URL.Path, "gone") {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(mp4Head+strings.Repeat("x", 5000)))
			return
		}
		handle(w, r)
	}))
	old := []string{xAPI, xWeb, tiktokWeb, instagramWeb}
	xAPI, xWeb, tiktokWeb, instagramWeb = s.URL, s.URL, s.URL, s.URL
	t.Cleanup(func() {
		s.Close()
		xAPI, xWeb, tiktokWeb, instagramWeb = old[0], old[1], old[2], old[3]
	})
	return s.URL
}

// toServer answers requests for any host from the test server at this URL.
type toServer string

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	to := r.Clone(r.Context())
	to.URL.Scheme, to.URL.Host = "http", strings.TrimPrefix(string(s), "http://")
	resp, err := http.DefaultTransport.RoundTrip(to)
	if resp != nil {
		resp.Request = r
	}
	return resp, err
}

// summary describes what is found at an address, or the error.
func summary(c *Client, address string) string {
	page, err := c.Find(context.Background(), address)
	if err != nil {
		return "error: " + err.Error()
	}
	var out []string
	for _, e := range page.Entries {
		m, err := c.Media(context.Background(), e)
		if err != nil {
			return "error: " + err.Error()
		}
		s := fmt.Sprintf("%s by %s", m.Title, m.Author)
		for _, f := range append(m.VideoFormats(), m.AudioFormats()...) {
			s += fmt.Sprintf(" [%s %s %s %d]", f.Resolution(), f.VideoCodec, f.File[strings.LastIndexByte(f.File, '/')+1:], f.Size)
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func TestX(t *testing.T) {
	video := func(name string) string {
		return `{"type":"video","video_info":{"duration_millis":1500,"variants":[
			{"content_type":"application/x-mpegURL","url":"HOST/` + name + `.m3u8"},
			{"bitrate":256000,"content_type":"video/mp4","url":"HOST/vid/320x180/` + name + `-s.mp4?tag=1"},
			{"bitrate":2176000,"content_type":"video/mp4","url":"HOST/vid/1280x720/` + name + `.mp4"}]}}`
	}
	tweet := func(text, media, more string) string {
		return `{"__typename":"Tweet","core":{"user_results":{"result":{"legacy":{"name":"Ann"}}}},
			"legacy":{"full_text":"` + text + `","extended_entities":{"media":[` + media + `]}` + more
	}
	const size = " 5024]"
	answers := map[string][2]string{ // post: what the API says, what is found
		"1":  {tweet("Cats &amp; dogs https://t.co/x", video("a"), "}}"), "Cats & dogs by Ann [720p  a.mp4" + size + " [180p  a-s.mp4?tag=1" + size},
		"2":  {tweet("Two", video("a-gone")+","+`{"type":"photo"},`+video("b"), "}}"), "error: nothing found at this address"},
		"3":  {`{"__typename":"TweetWithVisibilityResults","tweet":` + tweet("", video("a"), "}}") + "}", "Video by Ann by Ann [720p"},
		"4":  {`{"__typename":"TweetTombstone","tombstone":{"text":{"text":"This Post is from a suspended account. Learn more"}}}`, "error: X does not show this post: This Post is from a suspended account."},
		"5":  {`{"__typename":"TweetUnavailable","reason":"NsfwLoggedOut"}`, "error: X only shows this post to people who are logged in"},
		"6":  {`{"__typename":"TweetUnavailable","reason":"Protected"}`, "error: X does not show this post (protected)"},
		"7":  {tweet("RT", "", `,"retweeted_status_result":{"result":`+tweet("Original", video("r"), "}}")+"}}}"), "Original by Ann [720p  r.mp4"},
		"8":  {tweet("Quote", "", `},"quoted_status_result":{"result":`+tweet("Q", video("q"), "}}")+"}}"), "Quote by Ann [720p  q.mp4"},
		"9":  {tweet("Look", "", `,"entities":{"urls":[{"expanded_url":"https://youtu.be/aqz-KE-bpKQ"}]}}}`), " by "},
		"10": {tweet("Live", "", `,"entities":{"urls":[{"expanded_url":"https://x.com/i/broadcasts/1abc"}]}}}`), "Launch by Bob [source   0]"},
		"11": {tweet("Only text", "", "}}"), "error: there is no video in this post"},
		"12": {tweet("Ad", "", `},"card":{"legacy":{"binding_values":[{"key":"unified_card","value":{"string_value":"{\"media_entities\":{\"1\":{\"type\":\"video\",\"video_info\":{\"variants\":[{\"content_type\":\"video/mp4\",\"url\":\"HOST/vid/640x360/ad.mp4\"}]}}}}"}}]}}}`), "Ad by Ann [360p  ad.mp4"},
		"13": {tweet("Poll", "", `},"card":{"legacy":{"name":"poll2choice_video","binding_values":[{"key":"player_stream_url","value":{"string_value":"HOST/1.vmap"}}]}}}`), "Poll by Ann [360p  poll.mp4" + size},
		"14": {tweet("Talk", "", `},"card":{"legacy":{"name":"3691233323:audiospace","binding_values":[{"key":"id","value":{"string_value":"1talk"}}]}}}`), "A talk by Cat [source   0]"},
	}
	// A link shown as a player is the post's own video, so it comes before a quoted one.
	answers["15"] = [2]string{tweet("Cartoon", "", `},"card":{"legacy":{"name":"player","binding_values":[{"key":"player_url","value":{"string_value":"HOST/cartoon.mp4"}}]}},"quoted_status_result":{"result":`+tweet("Q", video("q"), "}}")+"}}"),
		"cartoon by  [source  cartoon.mp4 5024]; Cartoon quoted by Ann [720p  q.mp4"}
	answers["16"] = [2]string{strings.Replace(answers["15"][0], "cartoon.mp4", "gone.mp4", 1), "Cartoon quoted by Ann [720p  q.mp4"}
	recordings := map[string][2]string{ // the same for broadcasts and spaces
		"broadcasts/1abc":  {`"broadcast":{"state":"Ended","media_key":"live","status":"Launch","available_for_replay":true,"user_results":{"result":{"core":{"name":"Bob"}}}}`, "Launch by Bob [source   0]"},
		"broadcasts/1now":  {`"broadcast":{"state":"RUNNING","media_key":"live"}`, "error: " + ErrLive.Error()},
		"broadcasts/1soon": {`"broadcast":{"state":"NOT_STARTED"}`, "error: this has not started yet"},
		"broadcasts/1geo":  {`"broadcast":{"state":"Ended","media_key":"geoblocked","available_for_replay":true}`, "error: X says this recording is not available from your location"},
		"spaces/1talk":     {`"audioSpace":{"metadata":{"state":"Ended","media_key":"talk","title":"A talk","is_space_available_for_replay":true,"creator_results":{"result":{"core":{"name":"Cat"}}}}}`, "A talk by Cat [source   0]"},
		"spaces/1lost":     {`"audioSpace":{"metadata":{"state":"TimedOut","media_key":"talk"}}`, "error: this is over, and no recording of it was kept"},
		"spaces/1none":     {`"audioSpace":{}`, "error: X has nothing at this address"},
	}
	host := ""
	host = posts(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.vmap":
			fmt.Fprintf(w, `<vmap:VMAP xmlns:tw="x"><tw:videoVariants><tw:videoVariant url="%s" content_type="video/mp4" bit_rate="832000"/>
				<tw:videoVariant url="x.m3u8" content_type="application/x-mpegURL"/></tw:videoVariants></vmap:VMAP>`, url.QueryEscape(host+"/vid/640x360/poll.mp4"))
			return
		case "/live.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\n1.ts\n#EXT-X-ENDLIST\n")
			return
		case "/talk.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\n1.aac\n#EXT-X-ENDLIST\n")
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+xBearer {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/1.1/guest/activate.json" && r.Method == "POST" {
			fmt.Fprint(w, `{"guest_token":"42"}`)
			return
		}
		if r.Header.Get("X-Guest-Token") != "42" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if key, ok := strings.CutPrefix(r.URL.Path, "/1.1/live_video_stream/status/"); ok {
			fmt.Fprintf(w, `{"source":{"location":"%s/%s.m3u8"}}`, host, strings.Replace(key, "geoblocked", "geoblocked/x", 1))
			return
		}
		id := strings.Split(r.URL.Query().Get("variables"), `"`)[3]
		if a, ok := answers[id]; ok {
			fmt.Fprintf(w, `{"data":{"tweetResult":{"result":%s}}}`, strings.ReplaceAll(a[0], "HOST", host))
			return
		}
		for address, a := range recordings {
			if strings.HasSuffix(address, "/"+id) {
				fmt.Fprintf(w, `{"data":{%s}}`, a[0])
				return
			}
		}
		fmt.Fprint(w, `{"data":{"tweetResult":{}}}`)
	})
	c := NewClient(4)
	for id, a := range answers {
		if got := summary(c, "https://x.com/someone/status/"+id); !strings.HasPrefix(got, a[1]) {
			t.Errorf("post %s:\n got %s\nwant %s", id, got, a[1])
		}
	}
	for address, a := range recordings {
		if got := summary(c, "https://x.com/i/"+address); !strings.HasPrefix(got, a[1]) {
			t.Errorf("%s:\n got %s\nwant %s", address, got, a[1])
		}
	}
	page, err := c.Find(context.Background(), "https://x.com/i/spaces/1talk")
	if err != nil {
		t.Fatal(err)
	}
	if m, err := c.Media(context.Background(), page.Entries[0]); err != nil || len(m.VideoFormats()) != 0 {
		t.Errorf("a space should be audio only: %+v, %v", m, err)
	}
	for address, want := range map[string]string{
		"https://twitter.com/i/web/status/2/video/3?s=20":              "Two by Ann [720p  b.mp4",
		"https://mobile.twitter.com/a/statuses/1":                      "Cats & dogs by Ann",
		"https://platform.twitter.com/embed/Tweet.html?dnt=true&id=1&": "Cats & dogs by Ann",
		"https://x.com/a/status/404":                                   "error: there is no post at this address",
		"https://x.com/someone":                                        "error: this is a profile",
	} {
		if got := summary(c, address); !strings.HasPrefix(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", address, got, want)
		}
	}
}

func TestTikTok(t *testing.T) {
	address := func(codec, urls string, w, h int) string {
		return fmt.Sprintf(`{"Bitrate":700000,"CodecType":%q,"PlayAddr":{"Width":%d,"Height":%d,"UrlList":[%s]}}`, codec, w, h, urls)
	}
	items := map[string][2]string{
		"1": {`"itemInfo":{"itemStruct":{"desc":"Fish dress","author":{"uniqueId":"eve"},"video":{"duration":30,"bitrateInfo":[` +
			address("h264", `"HOST/h264-gone.mp4","HOST/h264.mp4"`, 576, 1024) + "," +
			address("h265_hvc1", `"HOST/media-video-hvc1/silent.mp4","HOST/hevc.mp4"`, 720, 1280) + "," +
			address("bytevc2", `"HOST/vvc.mp4"`, 1080, 1920) + `]}}}`, "Fish dress by eve [720p hevc hevc.mp4 5024] [576p h264 h264.mp4 5024]"},
		"2":  {`"itemInfo":{"itemStruct":{"desc":"","author":{"uniqueId":"eve"},"video":{"width":576,"height":1024,"playAddr":"HOST/play.mp4"}}}`, "Video by eve by eve [576p  play.mp4 5024]"},
		"3":  {`"itemInfo":{"itemStruct":{"desc":"Photos","imagePost":{"images":[]},"video":{},"music":{"playUrl":"HOST/song.mp4","duration":9}}}`, "Photos by  [source  song.mp4 5024]"},
		"4":  {`"statusCode":10204`, "error: TikTok says this post is not available from your location"},
		"5":  {`"statusCode":10222`, "error: this post is private"},
		"6":  {`"statusCode":100`, "error: this post is not available (TikTok status 100)"},
		"7":  {`"itemInfo":{"itemStruct":{"isContentClassified":true}}`, "error: TikTok only shows this post to people who are logged in"},
		"99": {"", "error: TikTok did not send the post"},
	}
	prefix := []byte("prefix")
	hash := sha256.Sum256([]byte("prefix4321"))
	challenge := base64.RawStdEncoding.EncodeToString([]byte(fmt.Sprintf(`{"v":{"a":%q,"b":1,"c":%q},"s":"x"}`,
		base64.StdEncoding.EncodeToString(prefix), base64.StdEncoding.EncodeToString(hash[:]))))
	host := ""
	host = posts(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/t/") {
			http.Redirect(w, r, "https://www.tiktok.com/@eve/video/1", http.StatusFound)
			return
		}
		k, err := r.Cookie("_wafchallengeid")
		if err != nil {
			fmt.Fprintf(w, `Please wait... <p id="wci" class="_wafchallengeid"></p> <p id="cs" class="%s"></p> <p id="rci" class="extra"></p> <p id="rs" class=""></p>`, challenge)
			return
		}
		answer, _ := base64.StdEncoding.DecodeString(k.Value)
		if want := `"d":"` + base64.StdEncoding.EncodeToString([]byte("4321")) + `"`; !strings.Contains(string(answer), want) {
			t.Errorf("wrong answer to the wait page: %s", answer)
		}
		id := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		if a := items[id][0]; a != "" {
			fmt.Fprintf(w, `<script id="__UNIVERSAL_DATA_FOR_REHYDRATION__">{"__DEFAULT_SCOPE__":{"webapp.video-detail":{%s}}}</script>`, strings.ReplaceAll(a, "HOST", host))
		}
	})
	c := NewClient(4)
	c.http.Transport = toServer(host)
	for id, a := range items {
		if got := summary(c, "https://www.tiktok.com/@eve/video/"+id); !strings.HasPrefix(got, a[1]) {
			t.Errorf("post %s:\n got %s\nwant %s", id, got, a[1])
		}
	}
	for _, address := range []string{"https://vm.tiktok.com/t/ZT123", "https://www.tiktok.com/@/photo/1?lang=en", "https://www.tiktok.com/embed/v2/1", "https://www.tiktokv.com/share/video/1/", "https://m.tiktok.com/v/1.html"} {
		if got := summary(c, address); !strings.HasPrefix(got, "Fish dress") {
			t.Errorf("%s: got %s", address, got)
		}
	}
	if got := summary(c, "https://www.tiktok.com/@some.one?lang=en"); !strings.HasPrefix(got, "error: this is a profile") {
		t.Errorf("profile: got %s", got)
	}
	if _, err := solveWait(`<p id="wci" class="x">`, "bm9wZQ"); err == nil {
		t.Error("an unknown wait page should fail")
	}
}

func TestInstagram(t *testing.T) {
	const manifest = `"video_dash_manifest":"<MPD type=\"static\" mediaPresentationDuration=\"PT5S\"><Period>` +
		`<AdaptationSet><Representation mimeType=\"video/mp4\" codecs=\"avc1.64001F\" width=\"720\" height=\"1280\" bandwidth=\"8000\"><BaseURL>HOST/v.mp4<\/BaseURL><\/Representation><\/AdaptationSet>` +
		`<AdaptationSet><Representation mimeType=\"audio/mp4\" codecs=\"mp4a.40.5\" bandwidth=\"8000\"><BaseURL>HOST/a.mp4<\/BaseURL><\/Representation><\/AdaptationSet><\/Period><\/MPD>"`
	const versions = `"video_versions":[{"url":"HOST/plain.mp4"},{"url":"HOST/plain.mp4"}],"original_width":640,"original_height":640`
	items := map[string][2]string{
		"reel1": {`{"caption":{"text":"A reel\nwith lines"},"user":{"username":"ann"},` + versions + "," + manifest + "}", "A reel with lines by ann [720p h264 v.mp4 5000] [source  a.mp4 5000]"},
		"plain": {`{"caption":null,"user":{"username":"ann"},` + versions + "}", "Video by ann by ann [640p  plain.mp4 5024]"},
		"album": {`{"caption":{"text":"Album"},"user":{"username":"ann"},"carousel_media":[{` + versions + `},{"video_versions":null},{` + versions + `}]}`, "Album 1 by ann [640p  plain.mp4 5024]; Album 2 by ann [640p  plain.mp4 5024]"},
		"photo": {`{"caption":{"text":"A photo"},"video_versions":null}`, "error: there is no video in this post"},
		"gated": {`null`, "error: Instagram only shows this post to people who are logged in"},
	}
	host := ""
	host = posts(t, func(w http.ResponseWriter, r *http.Request) {
		id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/p/"), "/")
		if id == "limit" {
			http.Redirect(w, r, "/accounts/login/?next=x", http.StatusFound)
			return
		}
		if a, ok := items[id]; ok {
			fmt.Fprintf(w, `<script type="application/json" data-sjs>{"x":{"if_not_gated_logged_out":null}}</script><script data-sjs>{"x":{"if_not_gated_logged_out":%s}}</script>`, strings.ReplaceAll(a[0], "HOST", host))
		}
	})
	c := NewClient(4)
	for id, a := range items {
		if got := summary(c, "https://www.instagram.com/p/"+id+"/"); !strings.HasPrefix(got, a[1]) {
			t.Errorf("post %s:\n got %s\nwant %s", id, got, a[1])
		}
	}
	for address, want := range map[string]string{
		"https://instagram.com/reel/reel1/?igsh=abc":   "A reel",
		"https://www.instagram.com/reels/reel1":        "A reel",
		"https://www.instagram.com/ann/reel/reel1/":    "A reel",
		"https://www.instagram.com/p/reel1/embed/":     "A reel",
		"https://www.instagram.com/p/limit/":           "error: Instagram asks for a login",
		"https://www.instagram.com/ann.b/":             "error: this is a profile",
		"https://www.instagram.com/reels/audio/12345/": "error: this is a profile",
	} {
		if got := summary(c, address); !strings.HasPrefix(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", address, got, want)
		}
	}
}

func TestPostTitle(t *testing.T) {
	long := strings.Repeat("word ", 30)
	for in, want := range map[string]string{
		"One\n two  https://t.co/abc": "One two",
		"https://t.co/abc":            "Video by Ann",
		long:                          strings.TrimSpace(long[:70]),
		strings.Repeat("語", 100):      strings.Repeat("語", maxTitle),
	} {
		if got := postTitle(in, "Ann"); got != want {
			t.Errorf("postTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
