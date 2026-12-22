package generic

import (
	"fmt"
	"mime"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"
)

// Media is one video or audio recording with the qualities it comes in.
type Media struct {
	Title    string
	Author   string
	Duration time.Duration // 0 if unknown
	Formats  []Format
	YouTube  string // video ID, when the page embeds a YouTube video
}

// Format is one downloadable quality. Exactly one of File, HLS and Segments
// says where the data is.
type Format struct {
	File     string    // URL of a plain file
	HLS      string    // URL of an HLS media playlist
	Segments []Segment // DASH segments

	Ext        string // container of the data: mp4, webm, ts, mp3, ...
	VideoCodec string // h264, vp9, ...; "" if unknown
	AudioCodec string
	HasVideo   bool
	HasAudio   bool // false if the audio is a separate format (see AudioGroup)
	AudioGroup string
	Width      int
	Height     int
	FPS        float64
	HDR        string
	Label      string // quality name given by the page
	Language   string
	Default    bool  // the default audio track
	Bitrate    int   // bits per second, 0 if unknown
	Size       int64 // bytes, 0 if unknown
	Referer    string
}

// Resolution names the quality, e.g. "1080p60" or "source".
func (f Format) Resolution() string {
	h := f.Height
	if f.Width > 0 && f.Width < h {
		h = f.Width // vertical video
	}
	switch {
	case h > 0:
		s := fmt.Sprintf("%dp", h)
		if f.FPS > 30.5 {
			s += fmt.Sprintf("%.0f", f.FPS)
		}
		if f.HDR != "" {
			s += " " + f.HDR
		}
		return s
	case f.Label != "":
		return f.Label
	}
	return "source"
}

// Split reports whether video and audio are separate downloads.
func (m *Media) Split(f Format) bool { return f.HasVideo && !f.HasAudio && len(m.AudioFor(f)) > 0 }

var codecRank = map[string]int{"h264": 0, "av1": 1, "hevc": 2, "vp9": 3}

// VideoFormats returns the formats with video, best first: resolution, frame
// rate, SDR before HDR, codec compatibility, bitrate.
func (m *Media) VideoFormats() []Format {
	var list []Format
	for _, f := range m.Formats {
		if f.HasVideo {
			list = append(list, f)
		}
	}
	rank := func(c string) int {
		if r, ok := codecRank[c]; ok {
			return r
		}
		return len(codecRank)
	}
	// HLS lists each video once per audio codec, and the bitrate includes the
	// audio: without a discount the variant with Dolby audio would always win.
	groups := make(map[string]bool)
	for _, f := range m.Formats {
		if !f.HasVideo && dolby(f) {
			groups[f.AudioGroup] = true
		}
	}
	bitrate := func(f Format) int {
		if dolby(f) || (!f.HasAudio && groups[f.AudioGroup]) {
			return f.Bitrate - 640_000
		}
		return f.Bitrate
	}
	sort.SliceStable(list, func(a, b int) bool {
		x, y := list[a], list[b]
		if xs, ys := x.Height*max(x.Width, 1), y.Height*max(y.Width, 1); xs != ys && (x.Width > 0) == (y.Width > 0) {
			return xs > ys
		}
		if x.Height != y.Height {
			return x.Height > y.Height
		}
		if x.FPS != y.FPS {
			return x.FPS > y.FPS
		}
		if (x.HDR == "") != (y.HDR == "") {
			return x.HDR == ""
		}
		if rx, ry := rank(x.VideoCodec), rank(y.VideoCodec); rx != ry {
			return rx < ry
		}
		if bx, by := bitrate(x), bitrate(y); bx != by {
			return bx > by
		}
		return x.Size > y.Size
	})
	return list
}

// dolby reports whether the audio is AC-3 or E-AC-3, which browsers and many
// players cannot play.
func dolby(f Format) bool { return f.AudioCodec == "ac3" || f.AudioCodec == "eac3" }

// AudioFormats returns the audio-only formats, default language first, then
// the ones that play everywhere, then best bitrate.
func (m *Media) AudioFormats() []Format {
	var list []Format
	for _, f := range m.Formats {
		if !f.HasVideo && f.HasAudio {
			list = append(list, f)
		}
	}
	sort.SliceStable(list, func(a, b int) bool {
		x, y := list[a], list[b]
		if x.Default != y.Default {
			return x.Default
		}
		if dolby(x) != dolby(y) {
			return dolby(y)
		}
		return x.Bitrate > y.Bitrate
	})
	return list
}

// AudioFor returns the audio formats that go with a video format.
func (m *Media) AudioFor(v Format) []Format {
	var list []Format
	for _, f := range m.AudioFormats() {
		if f.AudioGroup == v.AudioGroup {
			list = append(list, f)
		}
	}
	return list
}

// mediaExts are the file types saved as they are. The list also keeps pages
// from choosing a dangerous extension for the output file.
var mediaExts = map[string]bool{ // value: has video
	"mp4": true, "m4v": true, "mov": true, "webm": true, "mkv": true, "ogv": true, "avi": true,
	"flv": true, "wmv": true, "mpg": true, "mpeg": true, "ts": true, "3gp": true,
	"m4a": false, "mp3": false, "aac": false, "ogg": false, "oga": false, "opus": false,
	"wav": false, "flac": false, "wma": false, "m4b": false, "weba": false,
}

var mimeExts = map[string]string{
	"video/mp4": "mp4", "video/x-m4v": "m4v", "video/quicktime": "mov", "video/webm": "webm",
	"video/x-matroska": "mkv", "video/ogg": "ogv", "video/x-msvideo": "avi", "video/x-flv": "flv",
	"video/x-ms-wmv": "wmv", "video/mpeg": "mpg", "video/mp2t": "ts", "video/3gpp": "3gp",
	"application/mp4": "mp4", "audio/mp4": "m4a", "audio/x-m4a": "m4a", "audio/m4a": "m4a",
	"audio/mpeg": "mp3", "audio/mp3": "mp3", "audio/aac": "aac", "audio/aacp": "aac",
	"audio/ogg": "ogg", "application/ogg": "ogg", "audio/opus": "opus", "audio/wav": "wav",
	"audio/x-wav": "wav", "audio/flac": "flac", "audio/x-flac": "flac", "audio/webm": "weba",
	"application/vnd.apple.mpegurl": "m3u8", "application/x-mpegurl": "m3u8", "audio/mpegurl": "m3u8",
	"audio/x-mpegurl": "m3u8", "application/dash+xml": "mpd", "video/vnd.mpeg.dash.mpd": "mpd",
}

// mimeExt maps a Content-Type or type attribute to an extension, or "".
func mimeExt(typ string) string {
	mt, _, err := mime.ParseMediaType(typ)
	if err != nil {
		mt, _, _ = strings.Cut(typ, ";")
	}
	return mimeExts[strings.ToLower(strings.TrimSpace(mt))]
}

// urlExt returns the media or manifest extension of a URL path, or "".
func urlExt(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(strings.TrimSuffix(u.Path, "/")), "."))
	if _, ok := mediaExts[ext]; ok || ext == "m3u8" || ext == "mpd" {
		return ext
	}
	return ""
}

// magicExt recognises a file by its first bytes.
func magicExt(b []byte) string {
	has := func(off int, s string) bool { return len(b) >= off+len(s) && string(b[off:off+len(s)]) == s }
	switch {
	case has(4, "ftypM4A"):
		return "m4a"
	case has(4, "ftypqt"):
		return "mov"
	case has(4, "ftyp"):
		return "mp4"
	case has(0, "\x1a\x45\xdf\xa3"):
		if strings.Contains(string(b[:min(len(b), 64)]), "webm") {
			return "webm"
		}
		return "mkv"
	case has(0, "OggS"):
		return "ogg"
	case has(0, "ID3"), has(0, "\xff\xfb"), has(0, "\xff\xf3"):
		return "mp3"
	case has(0, "fLaC"):
		return "flac"
	case has(0, "FLV"):
		return "flv"
	case has(0, "RIFF") && has(8, "WAVE"):
		return "wav"
	case has(0, "RIFF") && has(8, "AVI "):
		return "avi"
	case len(b) > 376 && b[0] == 0x47 && b[188] == 0x47 && b[376] == 0x47:
		return "ts"
	}
	return ""
}

// parseCodecs splits a CODECS attribute into normalized video and audio
// codec names.
func parseCodecs(s string) (video, audio string) {
	for _, c := range strings.Split(s, ",") {
		c = strings.ToLower(strings.TrimSpace(c))
		id, _, _ := strings.Cut(c, ".")
		switch id {
		case "avc1", "avc3":
			video = "h264"
		case "hvc1", "hev1":
			video = "hevc"
		case "dvh1", "dvhe", "dva1", "dvav", "dav1":
			video = "dolby"
		case "av01":
			video = "av1"
		case "vp09", "vp9":
			video = "vp9"
		case "vp8", "vp08":
			video = "vp8"
		case "mp4a":
			if audio = "aac"; c == "mp4a.40.34" || c == "mp4a.6b" || c == "mp4a.69" {
				audio = "mp3"
			}
		case "ac-3":
			audio = "ac3"
		case "ec-3":
			audio = "eac3"
		case "opus", "vorbis", "flac", "mp3":
			audio = id
		}
	}
	return video, audio
}
