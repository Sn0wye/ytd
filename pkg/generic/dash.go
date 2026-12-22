package generic

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type mpd struct {
	Type     string      `xml:"type,attr"`
	Duration string      `xml:"mediaPresentationDuration,attr"`
	BaseURL  []string    `xml:"BaseURL"`
	Periods  []mpdPeriod `xml:"Period"`
}

type mpdPeriod struct {
	Duration string   `xml:"duration,attr"`
	BaseURL  []string `xml:"BaseURL"`
	mpdAddressing
	Sets []mpdSet `xml:"AdaptationSet"`
}

type mpdSet struct {
	mpdCommon
	Lang        string    `xml:"lang,attr"`
	ContentType string    `xml:"contentType,attr"`
	BaseURL     []string  `xml:"BaseURL"`
	Roles       []mpdProp `xml:"Role"`
	Protection  []mpdProp `xml:"ContentProtection"`
	mpdAddressing
	Representations []mpdRepresentation `xml:"Representation"`
}

type mpdRepresentation struct {
	mpdCommon
	ID         string    `xml:"id,attr"`
	Bandwidth  int       `xml:"bandwidth,attr"`
	BaseURL    []string  `xml:"BaseURL"`
	Protection []mpdProp `xml:"ContentProtection"`
	mpdAddressing
}

type mpdProp struct {
	Scheme string `xml:"schemeIdUri,attr"`
	Value  string `xml:"value,attr"`
}

// mpdCommon holds attributes a representation inherits from its set.
type mpdCommon struct {
	MimeType  string    `xml:"mimeType,attr"`
	Codecs    string    `xml:"codecs,attr"`
	Width     int       `xml:"width,attr"`
	Height    int       `xml:"height,attr"`
	FrameRate string    `xml:"frameRate,attr"`
	Supp      []mpdProp `xml:"SupplementalProperty"`
	Essential []mpdProp `xml:"EssentialProperty"`
}

// mpdAddressing says how to find the segments. Each level can override it.
type mpdAddressing struct {
	Template *mpdTemplate `xml:"SegmentTemplate"`
	List     *mpdList     `xml:"SegmentList"`
}

type mpdTemplate struct {
	Media     string `xml:"media,attr"`
	Init      string `xml:"initialization,attr"`
	Start     *int64 `xml:"startNumber,attr"`
	Timescale int64  `xml:"timescale,attr"`
	Duration  int64  `xml:"duration,attr"`
	Timeline  *struct {
		S []struct {
			T *int64 `xml:"t,attr"`
			D int64  `xml:"d,attr"`
			R int64  `xml:"r,attr"`
		} `xml:"S"`
	} `xml:"SegmentTimeline"`
}

type mpdList struct {
	Init *struct {
		URL   string `xml:"sourceURL,attr"`
		Range string `xml:"range,attr"`
	} `xml:"Initialization"`
	Timescale int64 `xml:"timescale,attr"`
	Duration  int64 `xml:"duration,attr"`
	URLs      []struct {
		Media string `xml:"media,attr"`
		Range string `xml:"mediaRange,attr"`
	} `xml:"SegmentURL"`
}

const maxSegments = 200_000

// parseMPD turns a DASH manifest into formats.
func parseMPD(text string, base *url.URL, referer string) ([]Format, time.Duration, error) {
	var m mpd
	if err := unmarshalXML(text, &m); err != nil {
		return nil, 0, fmt.Errorf("bad DASH manifest: %w", err)
	}
	if m.Type == "dynamic" {
		return nil, 0, ErrLive
	}
	if len(m.Periods) == 0 {
		return nil, 0, errors.New("the DASH manifest is empty")
	}
	if len(m.Periods) > 1 {
		return nil, 0, errors.New("DASH manifests with several periods are not supported")
	}
	p := m.Periods[0]
	total := parseISODuration(p.Duration)
	if total == 0 {
		total = parseISODuration(m.Duration)
	}
	base = rebase(rebase(base, m.BaseURL), p.BaseURL)

	var out []Format
	drm := false
	for _, set := range p.Sets {
		setBase := rebase(base, set.BaseURL)
		for _, r := range set.Representations {
			c := inherit(r.mpdCommon, set.mpdCommon)
			kind := set.ContentType
			if t, _, _ := strings.Cut(c.MimeType, "/"); kind == "" || t == "video" || t == "audio" {
				kind = t
			}
			if kind != "video" && kind != "audio" {
				continue // subtitles, thumbnails
			}
			if len(r.Protection)+len(set.Protection) > 0 {
				drm = true
				continue
			}
			f := Format{Ext: mimeExt(c.MimeType), Bitrate: r.Bandwidth, Referer: referer,
				Size: int64(float64(r.Bandwidth) / 8 * total.Seconds())}
			if f.Ext == "" {
				f.Ext = "mp4"
			}
			if f.Ext == "weba" {
				f.Ext = "webm"
			}
			f.VideoCodec, f.AudioCodec = parseCodecs(c.Codecs)
			if f.HasVideo = kind == "video"; f.HasVideo {
				f.HasAudio = f.AudioCodec != "" // muxed representations are rare
				f.Width, f.Height, f.FPS = c.Width, c.Height, parseRate(c.FrameRate)
				f.HDR = hdr(append(c.Supp, c.Essential...))
			} else {
				f.HasAudio, f.Language = true, set.Lang
				if f.Ext == "mp4" {
					f.Ext = "m4a"
				}
				for _, role := range set.Roles {
					f.Default = f.Default || role.Value == "main"
				}
			}

			repBase := rebase(setBase, r.BaseURL)
			addr := r.mpdAddressing.or(set.mpdAddressing).or(p.mpdAddressing)
			var err error
			switch {
			case addr.Template != nil:
				f.Segments, err = addr.Template.segments(repBase, r, total)
			case addr.List != nil:
				f.Segments, err = addr.List.segments(repBase)
			case len(r.BaseURL)+len(set.BaseURL)+len(p.BaseURL)+len(m.BaseURL) > 0:
				f.File = repBase.String() // SegmentBase: one indexed file
			default:
				err = errors.New("the DASH manifest does not say where the media is")
			}
			if err != nil {
				return nil, 0, err
			}
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		if drm {
			return nil, 0, ErrDRM
		}
		return nil, 0, errors.New("the DASH manifest has no audio or video")
	}
	return out, total, nil
}

func rebase(base *url.URL, refs []string) *url.URL {
	if len(refs) == 0 {
		return base
	}
	u, err := base.Parse(strings.TrimSpace(refs[0]))
	if err != nil {
		return base
	}
	return u
}

func inherit(r, set mpdCommon) mpdCommon {
	if r.MimeType == "" {
		r.MimeType = set.MimeType
	}
	if r.Codecs == "" {
		r.Codecs = set.Codecs
	}
	if r.Width == 0 {
		r.Width = set.Width
	}
	if r.Height == 0 {
		r.Height = set.Height
	}
	if r.FrameRate == "" {
		r.FrameRate = set.FrameRate
	}
	r.Supp = append(r.Supp, set.Supp...)
	r.Essential = append(r.Essential, set.Essential...)
	return r
}

// or fills in what a lacks from the level above. A template can be split
// over levels, for example with only the timeline in the representation.
func (a mpdAddressing) or(up mpdAddressing) mpdAddressing {
	if a.Template == nil && a.List == nil {
		return up
	}
	if a.Template != nil && up.Template != nil {
		t, u := *a.Template, up.Template
		if t.Media == "" {
			t.Media = u.Media
		}
		if t.Init == "" {
			t.Init = u.Init
		}
		if t.Start == nil {
			t.Start = u.Start
		}
		if t.Timescale == 0 {
			t.Timescale = u.Timescale
		}
		if t.Duration == 0 {
			t.Duration = u.Duration
		}
		if t.Timeline == nil {
			t.Timeline = u.Timeline
		}
		a.Template = &t
	}
	return a
}

var templateVar = regexp.MustCompile(`\$(RepresentationID|Number|Time|Bandwidth)?(?:%0(\d+)d)?\$`)

func expand(tmpl string, r mpdRepresentation, number, t int64) string {
	return templateVar.ReplaceAllStringFunc(tmpl, func(m string) string {
		g := templateVar.FindStringSubmatch(m)
		var v int64
		switch g[1] {
		case "":
			return "$"
		case "RepresentationID":
			return r.ID
		case "Number":
			v = number
		case "Time":
			v = t
		case "Bandwidth":
			v = int64(r.Bandwidth)
		}
		width, _ := strconv.Atoi(g[2])
		return fmt.Sprintf("%0*d", min(width, 32), v)
	})
}

func (t *mpdTemplate) segments(base *url.URL, r mpdRepresentation, total time.Duration) ([]Segment, error) {
	bad := errors.New("the DASH manifest has a bad segment template")
	scale := t.Timescale
	if scale <= 0 {
		scale = 1
	}
	number := int64(1)
	if t.Start != nil {
		number = *t.Start
	}
	var out []Segment
	add := func(ref string, dur float64) bool {
		u := absolute(base, ref)
		if u == "" || len(out) >= maxSegments {
			return false
		}
		out = append(out, Segment{URL: u, Duration: dur})
		return true
	}
	if t.Init != "" && !add(expand(t.Init, r, number, 0), 0) {
		return nil, bad
	}
	if t.Media == "" {
		return nil, bad
	}

	if t.Timeline != nil {
		at := int64(0)
		s := t.Timeline.S
		for i, e := range s {
			if e.T != nil {
				at = *e.T
			}
			if e.D <= 0 {
				return nil, bad
			}
			repeat := e.R
			if repeat < 0 { // up to the next entry or the end
				end := int64(total.Seconds() * float64(scale))
				if i+1 < len(s) && s[i+1].T != nil {
					end = *s[i+1].T
				}
				repeat = (end-at+e.D-1)/e.D - 1
			}
			for ; repeat >= 0; repeat-- {
				if !add(expand(t.Media, r, number, at), float64(e.D)/float64(scale)) {
					return nil, bad
				}
				at += e.D
				number++
			}
		}
		return out, nil
	}

	if t.Duration <= 0 || total <= 0 {
		return nil, bad
	}
	dur := float64(t.Duration) / float64(scale)
	// Rounded so that 60.0001 s in 2 s segments is 30 of them, not 31.
	n := int64(math.Ceil(math.Round(total.Seconds()/dur*1000) / 1000))
	for i := range n {
		if !add(expand(t.Media, r, number+i, i*t.Duration), dur) {
			return nil, bad
		}
	}
	return out, nil
}

func (l *mpdList) segments(base *url.URL) ([]Segment, error) {
	var out []Segment
	add := func(ref, rng string, dur float64) error {
		s := Segment{URL: base.String(), Duration: dur}
		if ref != "" {
			s.URL = absolute(base, ref)
		}
		if rng != "" {
			var last int64
			if _, err := fmt.Sscanf(rng, "%d-%d", &s.Off, &last); err != nil || last < s.Off {
				return fmt.Errorf("bad byte range %q in the DASH manifest", rng)
			}
			s.Len = last - s.Off + 1
		}
		if s.URL == "" {
			return errors.New("the DASH manifest has a bad segment address")
		}
		out = append(out, s)
		return nil
	}
	if l.Init != nil {
		if err := add(l.Init.URL, l.Init.Range, 0); err != nil {
			return nil, err
		}
	}
	dur := float64(l.Duration) / float64(max(l.Timescale, 1))
	for _, u := range l.URLs {
		if err := add(u.Media, u.Range, dur); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func parseRate(s string) float64 {
	n, d, ok := strings.Cut(s, "/")
	num, _ := strconv.ParseFloat(n, 64)
	if ok {
		if den, _ := strconv.ParseFloat(d, 64); den > 0 {
			return num / den
		}
	}
	return num
}

func hdr(props []mpdProp) string {
	for _, p := range props {
		if strings.HasSuffix(p.Scheme, ":cicp:TransferCharacteristics") {
			switch p.Value {
			case "16":
				return "HDR10"
			case "18":
				return "HLG"
			}
		}
	}
	return ""
}

var isoDuration = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:([\d.]+)S)?)?$`)

// parseISODuration reads durations such as PT1H2M3.5S; anything else is 0.
func parseISODuration(s string) time.Duration {
	g := isoDuration.FindStringSubmatch(strings.TrimSpace(s))
	if g == nil {
		return 0
	}
	var secs float64
	for i, unit := range []float64{86400, 3600, 60, 1} {
		v, _ := strconv.ParseFloat(g[i+1], 64)
		secs += v * unit
	}
	if secs > 1e7 {
		return 0
	}
	return time.Duration(secs * float64(time.Second))
}
