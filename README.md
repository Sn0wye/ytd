# ytd

The last downloader you will ever need.

Download videos and audio from the terminal: YouTube and its playlists, X,
TikTok, Instagram, and most web pages that have a player on them. You choose the
video quality and the audio quality from a list, and ytd hands you back one file
in the format you asked for.

- **No login, no API key, no cookies.**
- **No other programs needed.** Extraction, parallel download and muxing are
  plain Go. ffmpeg is only used to re-encode (mp3 and `--h264`) and for a few
  uncommon streams of other sites.
- **Lossless.** Streams are copied as the site serves them, never re-encoded.
- **Fast.** About twice as fast as yt-dlp on the same YouTube streams, and
  1.6 to 5.4 times on other sites when the line is not the limit
  ([benchmark](#benchmark)).

## Install

```sh
brew tap sn0wye/tap
brew trust sn0wye/tap   # Homebrew 7+ refuses casks from untrusted taps
brew install ytd
```

Or with curl (macOS and Linux):

```sh
curl -fsSL https://raw.githubusercontent.com/Sn0wye/ytd/main/install.sh | sh
```

Or with Go:

```sh
go install github.com/Sn0wye/ytd@latest
```

Windows: download the zip from [Releases](https://github.com/Sn0wye/ytd/releases).

## Usage

```sh
ytd 'https://www.youtube.com/watch?v=aqz-KE-bpKQ'    # pick quality, get an mp4
ytd aqz-KE-bpKQ                                      # same, video ID only
ytd https://youtu.be/aqz-KE-bpKQ --best              # no prompts, best quality
ytd <url> --format webm                              # VP9/AV1 + Opus
ytd <url> --format mkv                               # any codec combination
ytd <url> --audio-only                               # m4a (AAC)
ytd <url> --format opus                              # Opus audio
ytd <url> --format mp3                               # needs ffmpeg
ytd <url> --h264                                     # VP9/AV1 -> H.264, needs ffmpeg
ytd 'https://www.youtube.com/playlist?list=PL...' --format mp3   # a whole playlist
ytd https://x.com/user/status/123                    # a post on X
ytd https://www.tiktok.com/@user/video/123           # a TikTok
ytd https://www.instagram.com/reel/ABC/              # a reel or a post
ytd https://example.com/page-with-a-video            # any other site
ytd https://example.com/video/master.m3u8            # HLS or DASH manifest
ytd https://example.com/podcast.rss --items 1-5      # episodes of a feed
```

Accepted YouTube inputs: `watch?v=`, `youtu.be/`, `shorts/`, `embed/`, `live/`,
`music.youtube.com` links, or a bare 11-character video ID. For playlists:
`playlist?list=` links (also on `music.youtube.com`) or a bare playlist ID.

Quote URLs that contain `?` or `&`. Without quotes, zsh treats `?` as a
filename pattern and stops with `no matches found` before ytd runs, and any
shell treats `&` as "run in background". To paste `watch?v=` links unquoted
in zsh, add this to `~/.zshrc`:

```sh
alias ytd='noglob ytd'
```

| Flag | Default | |
|---|---|---|
| `--format` | `mp4` (`m4a` with `-a`); see [Other sites](#other-sites) | `mp4`, `mkv`, `webm`, `m4a`, `opus`, `mp3` |
| `-a, --audio-only` | | audio only |
| `-b, --best` | | skip the prompts, pick the best quality |
| `-i, --itag` | | skip the prompts, pick streams by itag: `VIDEO+AUDIO` (e.g. `337+251`), or `AUDIO` with `-a`. Itags are shown in the selector |
| `-o, --output-dir` | `~/Downloads` | where the file goes |
| `-f, --filename` | slugified title | output name; a known extension also sets `--format` |
| `-c, --connections` | `8` | parallel connections |
| `--h264` | | re-encode to H.264 for old players |
| `-t, --tmp-dir` | system temp | where streams are stored before muxing |
| `--playlist` | | with a `watch?v=…&list=…` URL, download the whole playlist instead of the one video |
| `--items` | all | playlist, feed or page positions to download, e.g. `1-10,15` or `20-` |
| `--no-playlist-dir` | | save playlist videos directly in `--output-dir` instead of a sub-folder |

The selectors only list streams that fit the chosen format without
re-encoding:

| Format | Video | Audio |
|---|---|---|
| mp4 | H.264, AV1 | AAC |
| webm | VP9, AV1 | Opus |
| mkv | H.264, AV1, VP9 | AAC, Opus |
| m4a | | AAC |
| opus | | Opus |

Want 1440p/4K VP9 or Opus audio? Use `--format webm` or `--format mkv`.

Output files get title and artist metadata and never overwrite an existing file.

### Playlists

```sh
ytd 'https://www.youtube.com/playlist?list=PL...' --format mp3
ytd 'https://www.youtube.com/watch?v=ID&list=PL...' --playlist --items 1-10
```

- ytd lists the videos in a checklist with all of them selected. Press
  `space` (or `x`) to toggle one, `a` to select all or none, `i` to invert,
  `PgUp`/`PgDn` to scroll a page and `enter` to start. `--items` or `--best`
  skips the checklist, and so does running without a terminal (every video
  is downloaded).
- Every video gets the best quality that fits the format, without prompts
  (`--itag` and `--filename` cannot be used, since they are per video).
- Files go into a folder named after the playlist inside `--output-dir`.
- Videos already saved in that folder are skipped, so running the same
  command again resumes an interrupted playlist.
- A video that fails does not stop the others. A stream URL that expires
  (HTTP 403) is retried once with fresh URLs. At the end ytd prints how many
  were saved, skipped and failed, lists the failed ones and exits with 1 if
  any failed.
- A `watch?v=…&list=…` link still downloads just that video unless you add
  `--playlist`. Mixes (`list=RD…`) are generated per viewer and cannot be
  downloaded as a playlist.

### X, TikTok and Instagram

Paste the address of a post, as the share button gives it. No account is needed.

| Site | What works |
|---|---|
| X (Twitter) | videos and GIFs in posts, quoted posts, polls and ads; recordings of broadcasts; recordings of Spaces, as audio |
| TikTok | videos, without the watermark, and the music of photo posts |
| Instagram | reels, videos and the videos of a carousel |

A post with several videos works like a playlist, with a checklist and a folder.
`/video/2` at the end of an X address picks one of them. The text of the post
becomes the title and the file name. Profiles, stories and private posts do
[not work](#limitations).

### Other sites

Give ytd any address that is not YouTube and it looks for media there, the way
yt-dlp's generic extractor does. It understands:

- media files (mp4, webm, mkv, mov, mp3, m4a, ogg, flac and others);
- HLS (`.m3u8`) and DASH (`.mpd`) manifests, with AES-128 decryption and
  separate audio tracks;
- podcast feeds (RSS) and XSPF playlists;
- web pages, by HTML5 `<video>`/`<audio>`, player scripts (JW Player, Video.js
  and other players that list their files in the page), embedded players
  (YouTube, Vimeo, Wistia, Vidyard, Rumble, Bitmovin, Rutube, Mux, Cloudflare
  Stream, Acast, Vocaroo), JSON-LD, Open Graph and Twitter cards, iframes, and
  as a last resort any media address in the source.

Without `--format`, a media file is saved as it is. HLS and DASH become mp4, or
mkv when the codecs do not fit in mp4 (m4a or opus for audio). mp4 and mkv also
take HEVC, AC-3 and E-AC-3 from these sites.

A feed, or a page with several videos, works like a playlist: a checklist, a
folder named after it, `--items`, and files already saved are skipped.
`--itag` and `--playlist` only apply to YouTube.

## How it works

For YouTube:

1. **Extraction** (`pkg/youtube`), ported from yt-dlp's YouTube extractor.
   ytd gets an anonymous visitor ID from `youtube.com/sw.js_data` (3 KB, where
   yt-dlp downloads the 1 MB+ watch page) and calls the InnerTube `player`
   API as the visionOS client. yt-dlp ships that client as its "no JS runtime"
   default: it needs no PO token and returns stream URLs without signature or
   `n` challenges, so there is no player JavaScript to download and run.
2. **Download**: both streams are fetched at once, split into 10 MB ranges
   (yt-dlp's chunk size for YouTube) over 8 HTTP/1.1 connections, written in
   place with retries.
3. **Muxing** (`pkg/media`): fragmented MP4 and WebM demuxers, and writers for
   progressive MP4/M4A (moov first, edit lists kept for B-frames, iTunes
   tags), Matroska/WebM (with Cues for seeking) and Ogg Opus. AV1 temporal
   delimiters are dropped like ffmpeg does. The packets and timestamps match
   what `yt-dlp` + ffmpeg produce for the same streams.

For X, TikTok and Instagram, `pkg/generic` has a small extractor each, and the
rest is the same as for other sites:

- **X** (`x.go`) asks the API of X's web app as a visitor who is not logged in.
- **TikTok** (`tiktok.go`) reads the page of the post. TikTok sometimes answers
  with a "Please wait..." page first, which makes the browser find a number by
  trying hashes. ytd works that number out as the browser would, and so does yt-dlp.
- **Instagram** (`instagram.go`) reads the data in the page of the post, and uses
  its DASH manifest, which has better quality than the single file.

For other sites:

1. **Extraction** (`pkg/generic`). It tries the explicit places first (a
   `<video>` tag, a player's setup call) and the loose ones last, and checks
   that an address answers with media before it accepts it.
2. **Download**. Files are split into about two ranges per connection. A
   connection with nothing left to do takes over part of the slowest one's
   range when that saves time. If the server answers 403, 429 or 503, ytd uses
   fewer connections, and it waits as long as `Retry-After` says. HLS and DASH
   segments download in parallel and are written in order.
3. **Muxing** (`pkg/media`). An MPEG-TS and AAC demuxer splits HLS segments into
   frames while the rest downloads, so there is no second pass over the file.

## Benchmark

### YouTube

Method (`bench/bench.py`): both tools get the same streams (`ytd --itag V+A`
vs `yt-dlp --ignore-config -f V+A --merge-output-format …`) and run strictly
one at a time. Each round runs both back to back, alternating which goes
first, and the result is the per-round ratio `t_yt-dlp / t_ytd`: network
drift hits both runs of a pair alike, so the ratio cancels most of it. The
speedup is the geometric mean of 7 ratios with a 95% confidence interval. As a
cross-check, a googlevideo probe (80 MiB, 4 connections, a stream not under
test) before every run normalises each time to the mean line speed.
yt-dlp 2026.10.26 waits 4–6 s per run ("Sleeping … as required by the
site"), so the speedup is also shown with that wait removed. Times are wall
clock, including extraction and merging.

[b8wsjx7dFwM](https://www.youtube.com/watch?v=b8wsjx7dFwM) (6:00, 4K60 SDR,
3840x1600), best stream per codec plus the best audio for the container:

| Codec → container | Streams | ytd median | yt-dlp median | Speedup (95% CI) | Normalised | Without yt-dlp's sleep |
|---|---|---|---|---|---|---|
| H.264 1080p60 → mp4 | 299 + 140 AAC, 179 MiB | 3.6 s | 12.2 s | **3.46x** (3.19–3.75) | 3.33x (2.98–3.72) | 2.14x (1.93–2.36) |
| VP9 2160p60 → webm | 315 + 251 Opus, 603 MiB | 10.2 s | 23.9 s | **2.34x** (2.04–2.67) | – | 1.90x (1.63–2.23) |
| AV1 2160p60 → mp4 | 401 + 140 AAC, 627 MiB | 14.0 s | 30.0 s | **2.10x** (1.90–2.31) | 2.00x (1.61–2.49) | 1.79x (1.62–1.97) |

[LXb3EKWsInQ](https://www.youtube.com/watch?v=LXb3EKWsInQ) (5:14, 4K60 HDR10),
3 rounds, before the paired method:

| Codec → container | Streams | ytd median | yt-dlp median |
|---|---|---|---|
| H.264 1080p60 → mp4 | 299 + 140 AAC | 3.6 s | 12.4 s |
| VP9 2160p60 HDR → webm | 337 + 251 Opus | 18.1 s | 37.8 s |
| AV1 2160p60 HDR → webm | 701 + 251 Opus | 14.8 s | 37.6 s |

Every interval excludes 1.0. ytd's run-to-run variation (CV) was 4–11%,
yt-dlp's 7–11%. In every case the packets and timestamps of both outputs are
identical (`ffmpeg -f streamhash`, `-f framecrc`), and so are codec, colour
and HDR10 metadata (`ffprobe`). `yt-dlp -N 8` changed little (1–5%) because
it parallelises fragmented streams, not these plain HTTPS ones.

The VP9 normalised figure is missing because the line probe failed during
that run (rate limited). Heavy benchmarking eventually gets the IP flagged by
YouTube ("Sign in to confirm you're not a bot") for both tools; space the runs out.

### Other sites

Method (`bench/generic.py`): the same pairs of runs, one tool at a time, with
the order rotating every round, after a round that does not count and fills
the CDN's cache. Both tools pick the best quality. yt-dlp 2026.11.23 runs as it
comes and with `-N 8`, the same number of connections as ytd. All outputs of
the first round had identical bitstreams and packet counts.

| Source | ytd median | yt-dlp median | Speedup (95% CI) | yt-dlp `-N 8` median | Speedup over `-N 8` |
|---|---|---|---|---|---|
| [DASH 1080p](https://dash.akamaized.net/envivio/EnvivioDash3/manifest.mpd), 125 MiB, 7 rounds | 2.5 s | 12.9 s | **5.43x** (3.68–8.01) | 3.5 s | 1.39x (1.28–1.50) |
| File on a server slow per connection ([archive.org](https://archive.org/details/BigBuckBunny_124)), 59 MiB, 5 rounds | 8.5 s | 22.1 s | **2.63x** (2.12–3.25) | 22.4 s | 2.71x (2.24–3.29) |
| File on a fast CDN ([NASA](https://images.nasa.gov/)), 151 MiB, 7 rounds | 5.0 s | 6.6 s | **1.62x** (1.12–2.34) | 6.8 s | 1.37x (1.31–1.42) |
| [DASH 2160p](https://dash.akamaized.net/akamai/bbb_30fps/bbb_30fps.mpd), 895 MiB, 3 rounds | 15.1 s | 37.4 s | 3.31x (0.92–11.97) | 14.6 s | 1.01x (0.84–1.22) |
| [HLS 1080p](https://test-streams.mux.dev/x36xhzz/x36xhzz.m3u8), 465 MiB, 5 rounds | 9.8 s | 15.5 s | 1.89x (0.95–3.77) | 12.3 s | 1.37x (0.82–2.28) |

The gain comes from filling the line. When a site or a segmented stream leaves
one connection far below the line speed, ytd is several times faster. When a
few connections already fill it, there is little left to win, as in the last
two rows against `-N 8`. Those two rows also have wide intervals that include
1.0, because one yt-dlp run in each stalled (99 s and 49 s). A second session of
both, on the same line at about a third of its speed, shows the same limit:
1.21x (1.08–1.36) for DASH 2160p over 4 rounds and 1.12x (0.54–2.33) for HLS over 5.

Coverage (`bench/coverage.py`): of the 180 pages yt-dlp tests its own generic
extractor and embedded players with, yt-dlp 2026.11.23 finds media on 96 and
ytd on 83. ytd gets 69 of yt-dlp's 96 (72%), plus 14 that yt-dlp does not. Most
of the other 27 embed a player that needs code of its own, and the rest are
live streams, sites that block ytd and links that are gone. Old sites come and
go, so these numbers change a little from run to run.

## Limitations

YouTube:

- No 5.1 audio (those streams come from YouTube clients that need the player
  JavaScript) and no live streams.
- Age-restricted and members-only videos need a login, which ytd does not do.
- "Made for kids" videos are not served to the visionOS client.
- Private, deleted and members-only videos of a playlist are left out.
- YouTube changes its clients from time to time. If downloads start failing,
  compare `pkg/youtube/client.go` with `INNERTUBE_CLIENTS` in yt-dlp's
  `yt_dlp/extractor/youtube/_base.py`.

X, TikTok and Instagram:

- Only what the site shows to people who are not logged in. That leaves out
  private accounts, posts with an age limit, stories, and some Instagram posts.
- Single posts only, not profiles, hashtags or searches.
- TikTok hides some posts by country. ytd says so when that is the reason.
- After many downloads in a short time a site may ask for a login or answer
  HTTP 429. Waiting a while helps.
- These sites change without notice. If one stops working, compare its file in
  `pkg/generic` with the one of the same name in yt-dlp's `yt_dlp/extractor`
  (`twitter.py` for X).

Other sites:

- No login or cookies. yt-dlp has over 1,700 site extractors, while ytd has code
  for YouTube, X, TikTok and Instagram, and the generic one for the rest. Other
  sites that serve video through their own API, like Twitch, do not work.
- No live streams, no DRM and no subtitles.
- DASH manifests with several periods (usually ad breaks) are refused.
- ytd does not copy a browser's TLS handshake, so sites that check it
  (Dailymotion, some Cloudflare challenges) refuse it.
