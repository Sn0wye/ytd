package generic

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrLive is returned for streams that are still being broadcast.
	ErrLive = errors.New("live streams are not supported")
	// ErrDRM is returned for encrypted streams that need a licence.
	ErrDRM = errors.New("this video is DRM protected and cannot be downloaded")
)

// Segment is a piece of a stream. The pieces are joined in order.
type Segment struct {
	URL      string
	Off, Len int64 // byte range; Len 0 means the whole resource
	Duration float64
	key      *segmentKey
}

// segmentKey decrypts AES-128 segments.
type segmentKey struct {
	url string
	iv  [16]byte
}

// hlsAttrs parses an attribute list such as BANDWIDTH=1,CODECS="a,b".
func hlsAttrs(s string) map[string]string {
	out := make(map[string]string)
	for s != "" {
		name, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var val string
		if strings.HasPrefix(rest, `"`) {
			val, rest, _ = strings.Cut(rest[1:], `"`)
			_, rest, _ = strings.Cut(rest, ",")
		} else {
			val, rest, _ = strings.Cut(rest, ",")
		}
		out[strings.TrimSpace(name)] = strings.TrimSpace(val)
		s = rest
	}
	return out
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// hlsFormats turns a playlist into formats. A media playlist is one format
// of its own; a master playlist lists several.
func hlsFormats(text string, base *url.URL, referer string) ([]Format, error) {
	if !strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(text), "\ufeff"), "#EXTM3U") {
		return nil, errors.New("not an HLS playlist")
	}
	if strings.Contains(text, "#EXTINF") {
		video := true
		for _, l := range lines(text) {
			if !strings.HasPrefix(l, "#") { // radio and the like have .aac or .mp3 segments
				isVideo, known := mediaExts[urlExt(l)]
				video = isVideo || !known
				break
			}
		}
		return []Format{{HLS: base.String(), Ext: "ts", HasVideo: video, HasAudio: true, Referer: referer}}, nil
	}

	var out []Format
	groups := make(map[string]string) // audio groups with their own playlist -> codec
	list := lines(text)
	for _, l := range list {
		v, ok := strings.CutPrefix(l, "#EXT-X-MEDIA:")
		if !ok {
			continue
		}
		a := hlsAttrs(v)
		uri := absolute(base, a["URI"])
		if a["TYPE"] != "AUDIO" || uri == "" {
			continue
		}
		groups[a["GROUP-ID"]] = ""
		name := a["NAME"]
		if name == "" {
			name = a["LANGUAGE"]
		}
		out = append(out, Format{HLS: uri, Ext: "ts", HasAudio: true, AudioGroup: a["GROUP-ID"],
			Language: name, Default: a["DEFAULT"] == "YES", Referer: referer})
	}

	seen := make(map[string]bool)
	for i, l := range list {
		v, ok := strings.CutPrefix(l, "#EXT-X-STREAM-INF:")
		if !ok {
			continue
		}
		uri := ""
		for _, next := range list[i+1:] {
			if !strings.HasPrefix(next, "#") {
				uri = absolute(base, next)
				break
			}
		}
		a := hlsAttrs(v)
		video, audio := parseCodecs(a["CODECS"])
		f := Format{HLS: uri, Ext: "ts", VideoCodec: video, HasVideo: true, HasAudio: true, Referer: referer}
		group := a["AUDIO"]
		if _, split := groups[group]; split && group != "" {
			f.HasAudio, f.AudioGroup = false, group
			if audio != "" {
				groups[group] = audio
			}
		} else {
			f.AudioCodec = audio
		}
		w, h, _ := strings.Cut(strings.ToLower(a["RESOLUTION"]), "x")
		f.Width, _ = strconv.Atoi(w)
		f.Height, _ = strconv.Atoi(h)
		f.FPS, _ = strconv.ParseFloat(a["FRAME-RATE"], 64)
		if f.Bitrate, _ = strconv.Atoi(a["AVERAGE-BANDWIDTH"]); f.Bitrate == 0 {
			f.Bitrate, _ = strconv.Atoi(a["BANDWIDTH"])
		}
		switch a["VIDEO-RANGE"] {
		case "PQ":
			f.HDR = "HDR10"
		case "HLG":
			f.HDR = "HLG"
		}
		if audio != "" && video == "" && f.Height == 0 {
			f.HasVideo = false
			if !f.HasAudio {
				continue // the audio group itself is already listed
			}
		}
		// The same playlist is often listed once per audio group or CDN.
		key := fmt.Sprint(uri, f.AudioGroup)
		if uri == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, f)
	}
	for i := range out {
		if !out[i].HasVideo && out[i].AudioGroup != "" {
			out[i].AudioCodec = groups[out[i].AudioGroup]
		}
	}
	if len(out) == 0 {
		if strings.Contains(text, "#EXT-X-SESSION-KEY") {
			return nil, ErrDRM
		}
		return nil, errors.New("the HLS playlist is empty")
	}
	return out, nil
}

// hlsPlaylist is a parsed media playlist.
type hlsPlaylist struct {
	segments []Segment
	fmp4     bool
	duration time.Duration
}

// parseMediaPlaylist lists the segments of a media playlist.
func parseMediaPlaylist(text string, base *url.URL) (*hlsPlaylist, error) {
	p := &hlsPlaylist{}
	var (
		seq, next  int64 // media sequence number; end of the previous byte range
		dur, total float64
		off, size  int64
		key        *segmentKey
		explicitIV bool
		mapURI     string
		ended, ad  bool
	)
	byteRange := func(s string) error {
		n, at, hasAt := strings.Cut(s, "@")
		var err error
		if size, err = strconv.ParseInt(n, 10, 64); err != nil || size <= 0 {
			return fmt.Errorf("bad byte range %q in the HLS playlist", s)
		}
		if off = next; hasAt {
			if off, err = strconv.ParseInt(at, 10, 64); err != nil || off < 0 {
				return fmt.Errorf("bad byte range %q in the HLS playlist", s)
			}
		}
		next = off + size
		return nil
	}
	withIV := func() *segmentKey {
		if key == nil || explicitIV {
			return key
		}
		k := *key // the default IV is the sequence number
		for i := range 8 {
			k.iv[15-i] = byte(seq >> (8 * i))
		}
		return &k
	}

	for _, l := range lines(text) {
		tag, val, _ := strings.Cut(l, ":")
		switch {
		case tag == "#EXTINF":
			d, _, _ := strings.Cut(val, ",")
			dur, _ = strconv.ParseFloat(strings.TrimSpace(d), 64)
		case tag == "#EXT-X-MEDIA-SEQUENCE":
			seq, _ = strconv.ParseInt(val, 10, 64)
		case tag == "#EXT-X-BYTERANGE":
			if err := byteRange(val); err != nil {
				return nil, err
			}
		case tag == "#EXT-X-ENDLIST":
			ended = true
		case tag == "#EXT-X-PLAYLIST-TYPE" && val == "VOD":
			ended = true
		case tag == "#EXT-X-KEY":
			a := hlsAttrs(val)
			switch format := a["KEYFORMAT"]; {
			case a["METHOD"] == "NONE":
				key = nil
			case a["METHOD"] == "AES-128" && (format == "" || format == "identity"):
				key = &segmentKey{url: absolute(base, a["URI"])}
				if key.url == "" {
					return nil, errors.New("the HLS playlist has no usable decryption key")
				}
				iv := a["IV"]
				if explicitIV = len(iv) > 2; explicitIV {
					b, err := hex.DecodeString(strings.Repeat("0", max(0, 34-len(iv))) + iv[2:])
					if err != nil || len(b) != 16 {
						return nil, fmt.Errorf("bad IV %q in the HLS playlist", iv)
					}
					copy(key.iv[:], b)
				}
			default:
				return nil, ErrDRM
			}
		case tag == "#EXT-X-MAP":
			a := hlsAttrs(val)
			id := a["URI"] + a["BYTERANGE"]
			if id == mapURI {
				continue
			}
			if len(p.segments) > 0 {
				return nil, errors.New("the HLS stream switches between incompatible parts")
			}
			mapURI = id
			seg := Segment{URL: absolute(base, a["URI"]), key: withIV()}
			if r := a["BYTERANGE"]; r != "" {
				if next = 0; byteRange(r) != nil {
					return nil, fmt.Errorf("bad byte range %q in the HLS playlist", r)
				}
				seg.Off, seg.Len, size = off, size, 0
			}
			p.segments, p.fmp4 = append(p.segments, seg), true
		case strings.HasPrefix(l, "#ANVATO-SEGMENT-INFO"):
			ad = strings.Contains(l, "type=ad")
		case strings.HasPrefix(l, "#UPLYNK-SEGMENT"):
			ad = strings.HasSuffix(l, ",ad")
		case strings.HasPrefix(l, "#"):
		default:
			u := absolute(base, l)
			if u == "" {
				return nil, fmt.Errorf("bad segment address %q in the HLS playlist", l)
			}
			if !ad {
				p.segments = append(p.segments, Segment{URL: u, Off: off, Len: size, Duration: dur, key: withIV()})
				total += dur
			}
			seq++
			off, size, dur = 0, 0, 0
		}
	}
	if !ended {
		return nil, ErrLive
	}
	if total == 0 && len(p.segments) == 0 {
		return nil, errors.New("the HLS playlist is empty")
	}
	p.duration = time.Duration(total * float64(time.Second))
	return p, nil
}

// playlist fetches and parses the media playlist at rawURL.
func (c *Client) playlist(ctx context.Context, rawURL, referer string) (*hlsPlaylist, error) {
	c.mu.Lock()
	p := c.playlists[rawURL]
	c.mu.Unlock()
	if p != nil {
		return p, nil
	}
	text, base, err := c.get(ctx, rawURL, referer)
	if err != nil {
		return nil, err
	}
	if p, err = parseMediaPlaylist(text, base); err != nil {
		return nil, err
	}
	c.keep(rawURL, p)
	return p, nil
}

// keep remembers a parsed playlist, so the one looked at during extraction
// is not fetched again to download it.
func (c *Client) keep(rawURL string, p *hlsPlaylist) {
	c.mu.Lock()
	c.playlists[rawURL] = p
	c.mu.Unlock()
}
