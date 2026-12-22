package media

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
)

// ErrUnsupported means the stream is valid but holds something only ffmpeg
// can remux (HEVC in MPEG-TS, MP3 or LATM audio, ...).
var ErrUnsupported = errors.New("stream needs ffmpeg")

const (
	tsPacket = 188
	tsClock  = 90000 // ticks per second of PES timestamps
)

// SegmentDemuxer demuxes the MPEG-TS or packed AAC segments of an HLS stream
// as they arrive. Frames are copied into one elementary stream file per
// track, which the returned tracks read from.
type SegmentDemuxer struct {
	dir    string
	clock  tsTimeline
	pmtPID int
	pids   map[int]*tsStream
	order  []*tsStream
	packed *tsStream // packed audio segments have no transport layer
}

// tsStream is one elementary stream being rebuilt from PES packets.
type tsStream struct {
	track *Track
	file  *os.File
	w     *bufio.Writer
	size  int64

	pes     []byte // the PES packet being collected
	started bool

	// Video: Annex B bytes from the start of the current access unit on.
	// Units and PES packets need not begin together.
	es       []byte
	scanned  int  // how much of es was searched for start codes
	coded    bool // the unit has picture data already
	hasAUD   bool // units are marked by delimiters
	marks    []tsMark
	sps, pps [][]byte
	lastDur  int64

	// Audio: ADTS bytes not parsed yet.
	adts    []byte
	next    int64 // DTS of the next frame, in track timescale
	hasNext bool
}

// tsMark is a timestamp and the position in es its PES packet started at. It
// belongs to the first access unit that begins from there on.
type tsMark struct {
	pos      int
	pts, dts int64
}

// NewSegmentDemuxer returns a demuxer that keeps its files in dir.
func NewSegmentDemuxer(dir string) *SegmentDemuxer {
	return &SegmentDemuxer{dir: dir, pmtPID: -1, pids: make(map[int]*tsStream)}
}

// Close deletes the elementary stream files. Tracks cannot be read after it.
func (d *SegmentDemuxer) Close() {
	for _, s := range d.order {
		s.file.Close()
		os.Remove(s.file.Name())
	}
}

// Write demuxes the next segment. Segments must be complete and in order.
func (d *SegmentDemuxer) Write(seg []byte) error {
	if len(seg) == 0 {
		return nil
	}
	if d.pmtPID < 0 && (d.packed != nil || bytes.HasPrefix(seg, []byte("ID3")) || isADTS(seg)) {
		return d.writePacked(seg)
	}
	// Some servers prepend junk (or a fake image header) to the segment.
	start := syncOffset(seg)
	if start < 0 {
		return fmt.Errorf("%w: not an MPEG-TS segment", ErrUnsupported)
	}
	for b := seg[start:]; len(b) >= tsPacket; b = b[tsPacket:] {
		if b[0] != 0x47 {
			off := syncOffset(b)
			if off < 0 {
				break
			}
			b = b[off:]
		}
		if err := d.packet(b[:tsPacket]); err != nil {
			return err
		}
	}
	return nil
}

func syncOffset(b []byte) int {
	for i := 0; i < len(b) && i < 64<<10; i++ {
		if b[i] == 0x47 && (i+tsPacket >= len(b) || b[i+tsPacket] == 0x47) && (i+2*tsPacket >= len(b) || b[i+2*tsPacket] == 0x47) {
			if len(b)-i >= tsPacket {
				return i
			}
		}
	}
	return -1
}

func (d *SegmentDemuxer) packet(p []byte) error {
	start := p[1]&0x40 != 0
	pid := int(p[1]&0x1f)<<8 | int(p[2])
	stream := d.pids[pid]
	if pid != 0 && pid != d.pmtPID && stream == nil {
		return nil
	}
	if p[3]&0xc0 != 0 {
		return errors.New("the stream is scrambled")
	}
	if p[3]&0x10 == 0 { // no payload
		return nil
	}
	payload := p[4:]
	if p[3]&0x20 != 0 { // adaptation field
		n := int(payload[0]) + 1
		if n >= len(payload) {
			return nil
		}
		payload = payload[n:]
	}

	switch {
	case stream != nil:
		if start {
			if err := d.flushPES(stream); err != nil {
				return err
			}
			stream.started = true
		}
		if stream.started {
			stream.pes = append(stream.pes, payload...)
		}
		return nil
	case !start:
		return nil // tables longer than a packet are not needed
	case pid == 0:
		if t := section(payload, 0x00); t != nil {
			for t = t[5:]; len(t) >= 4; t = t[4:] {
				if be.Uint16(t) != 0 { // 0 is the network table
					d.pmtPID = int(be.Uint16(t[2:]) & 0x1fff)
					return nil
				}
			}
		}
		return nil
	default:
		return d.programMap(section(payload, 0x02))
	}
}

// section returns the body of a PSI section after its length field and
// without the CRC, or nil if it is not a whole section of the given table.
func section(p []byte, table byte) []byte {
	if len(p) < 1 || len(p) < int(p[0])+4 {
		return nil
	}
	p = p[1+int(p[0]):]
	n := int(be.Uint16(p[1:]) & 0xfff)
	if p[0] != table || n < 9 || len(p) < 3+n {
		return nil
	}
	return p[3 : 3+n-4]
}

func (d *SegmentDemuxer) programMap(b []byte) error {
	if len(b) < 9 {
		return nil
	}
	skip := 9 + int(be.Uint16(b[7:])&0xfff)
	if skip > len(b) {
		return nil
	}
	for b = b[skip:]; len(b) >= 5; {
		typ, pid := b[0], int(be.Uint16(b[1:])&0x1fff)
		if d.pids[pid] == nil {
			t := &Track{}
			switch typ {
			case 0x1b:
				t.Kind, t.Codec, t.Timescale = Video, "h264", tsClock
			case 0x0f:
				t.Kind, t.Codec = Audio, "aac"
			case 0x01, 0x02, 0x10, 0x24, 0x03, 0x04, 0x11, 0x81, 0x87, 0x06:
				return fmt.Errorf("%w: MPEG-TS stream type 0x%02x", ErrUnsupported, typ)
			default: // timed metadata, ad markers
				t = nil
			}
			// Extra programs and alternate tracks are left out, like ffmpeg
			// does by default.
			if t != nil && !slices.ContainsFunc(d.order, func(s *tsStream) bool { return s.track.Kind == t.Kind }) {
				s, err := d.newStream(t)
				if err != nil {
					return err
				}
				d.pids[pid] = s
			} else if t != nil {
				d.rebind(t.Kind, pid)
			}
		}
		n := 5 + int(be.Uint16(b[3:])&0xfff)
		if n > len(b) {
			return nil
		}
		b = b[n:]
	}
	return nil
}

// rebind moves a stream to a new PID when a splice changed the program map
// and the PID it used is gone from the data. Streams that are still running
// keep theirs.
func (d *SegmentDemuxer) rebind(kind Kind, pid int) {
	for old, s := range d.pids {
		if s.track.Kind == kind && !s.started {
			delete(d.pids, old)
			d.pids[pid] = s
			return
		}
	}
}

func (d *SegmentDemuxer) newStream(t *Track) (*tsStream, error) {
	f, err := os.CreateTemp(d.dir, "es-")
	if err != nil {
		return nil, err
	}
	t.Src = f
	s := &tsStream{track: t, file: f, w: bufio.NewWriterSize(f, 1<<20)}
	d.order = append(d.order, s)
	return s, nil
}

// flushPES handles the PES packet collected so far.
func (d *SegmentDemuxer) flushPES(s *tsStream) error {
	b := s.pes
	s.pes = s.pes[:0]
	if len(b) < 9 || b[0] != 0 || b[1] != 0 || b[2] != 1 {
		return nil
	}
	hdr := 9 + int(b[8])
	if hdr > len(b) {
		return nil
	}
	pts, dts, timed := int64(0), int64(0), false
	if b[7]&0x80 != 0 && b[8] >= 5 {
		pts, timed = timestamp(b[9:]), true
		dts = pts
		if b[7]&0x40 != 0 && b[8] >= 10 {
			dts = timestamp(b[14:])
		}
	}
	data := b[hdr:]
	if n := int(be.Uint16(b[4:])); n > 0 && 6+n >= hdr && 6+n <= len(b) {
		data = b[hdr : 6+n] // the rest is stuffing
	}

	if s.track.Kind == Audio {
		return s.audio(data, pts, timed, &d.clock)
	}
	if timed {
		last := int64(-1)
		if n := len(s.marks); n > 0 {
			last = s.marks[n-1].dts
		} else if n := len(s.track.Samples); n > 0 {
			last = s.track.Samples[n-1].DTS
		}
		if last >= 0 {
			last += max(s.lastDur, 1)
		}
		at := d.clock.at(dts, last)
		s.marks = append(s.marks, tsMark{pos: len(s.es), dts: at, pts: at + signed33(pts-dts)})
	}
	s.es = append(s.es, data...)
	return s.units()
}

func timestamp(b []byte) int64 {
	return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

// signed33 reads a difference of 33-bit timestamps as a signed number.
func signed33(v int64) int64 { return v << 31 >> 31 }

// tsTimeline turns the 33-bit clock of the segments, which wraps and starts
// over at splices, into one that only moves forward. Audio and video share
// it so they stay in sync across splices.
type tsTimeline struct {
	started bool
	raw     int64 // last timestamp, unwrapped
	offset  int64
}

// at returns the time of ts. expected is when the stream's last frame ends,
// or negative if there is none.
func (c *tsTimeline) at(ts, expected int64) int64 {
	if c.started {
		ts = c.raw + signed33(ts-c.raw)
	}
	c.started, c.raw = true, ts
	v := ts + c.offset
	if expected >= 0 && (v > expected+10*tsClock || v < expected-tsClock/2) {
		c.offset += expected - v
		v = expected
	}
	return v
}

// units writes the access units of es that are complete, which is known once
// the next one begins.
func (s *tsStream) units() error {
	start, pos := 0, s.scanned
	resume := pos // where to go on when more arrives
	for {
		i := bytes.Index(s.es[pos:], []byte{0, 0, 1})
		if i < 0 {
			resume = max(pos, len(s.es)-2) // it may end in half a start code
			break
		}
		if resume = pos + i; resume+4 >= len(s.es) {
			break
		}
		at := pos + i
		pos = at + 3
		typ, firstSlice := s.es[pos]&0x1f, s.es[pos+1]&0x80 != 0 // first_mb_in_slice == 0
		begins := false
		switch {
		case typ == 9:
			s.hasAUD, begins = true, true
		case s.hasAUD:
		case typ >= 6 && typ <= 8, typ >= 14 && typ <= 18:
			begins = s.coded
		case typ == 1 || typ == 5:
			// The second field of a picture looks like a new one, but has no
			// timestamp of its own.
			begins = s.coded && firstSlice && slices.ContainsFunc(s.marks, func(m tsMark) bool { return m.pos > start && m.pos <= at })
		}
		if begins {
			if s.coded { // without picture data it is only a leading zero or a cut-off unit
				if err := s.unit(start, at); err != nil {
					return err
				}
			}
			start, s.coded = at, false
		}
		s.coded = s.coded || typ == 1 || typ == 5
	}
	s.drop(start)
	s.scanned = resume - start
	return nil
}

// drop removes the first n bytes of es.
func (s *tsStream) drop(n int) {
	s.es = append(s.es[:0], s.es[n:]...)
	for i := range s.marks {
		s.marks[i].pos -= n
	}
}

// unit writes the access unit in es[from:to], converting its start codes to
// lengths.
func (s *tsStream) unit(from, to int) error {
	t := s.track
	n := 0
	for n < len(s.marks) && s.marks[n].pos <= from {
		n++
	}
	var pts, dts int64
	switch {
	case n > 0:
		pts, dts = s.marks[n-1].pts, s.marks[n-1].dts
		s.marks = s.marks[n:]
	case len(t.Samples) > 0: // several units in one PES packet
		last := t.Samples[len(t.Samples)-1]
		dts = last.DTS + s.lastDur
		pts = dts + int64(last.CTO)
	default:
		return nil
	}
	if n := len(t.Samples); n > 0 {
		dts = max(dts, t.Samples[n-1].DTS+1)
	}

	start, size, key := s.size, uint32(0), false
	for _, nal := range nalUnits(s.es[from:to]) {
		switch nal[0] & 0x1f {
		case 5:
			key = true
		case 6:
			key = key || hasRecoveryPoint(nal)
		case 7:
			s.sps = appendSet(s.sps, nal)
		case 8:
			s.pps = appendSet(s.pps, nal)
		}
		if err := s.write(be.AppendUint32(nil, uint32(len(nal)))); err != nil {
			return err
		}
		if err := s.write(nal); err != nil {
			return err
		}
		size += 4 + uint32(len(nal))
	}
	// Frames before the first keyframe cannot be decoded.
	if size == 0 || (len(t.Samples) == 0 && !key) {
		return nil
	}
	if n := len(t.Samples); n > 0 {
		prev := &t.Samples[n-1]
		s.lastDur = dts - prev.DTS
		prev.Dur = uint32(s.lastDur)
	}
	t.Samples = append(t.Samples, Sample{Offset: start, Size: size, DTS: dts, CTO: int32(pts - dts), Key: key})
	return nil
}

func (s *tsStream) write(b []byte) error {
	s.size += int64(len(b))
	_, err := s.w.Write(b)
	return err
}

func appendSet(sets [][]byte, nal []byte) [][]byte {
	if slices.ContainsFunc(sets, func(b []byte) bool { return bytes.Equal(b, nal) }) {
		return sets
	}
	return append(sets, bytes.Clone(nal))
}

// nalUnits splits an Annex B byte stream at its start codes.
func nalUnits(b []byte) [][]byte {
	code := []byte{0, 0, 1}
	var out [][]byte
	i := bytes.Index(b, code)
	for i >= 0 {
		b = b[i+3:]
		end := len(b)
		if i = bytes.Index(b, code); i >= 0 {
			end = i
		}
		if nal := bytes.TrimRight(b[:end], "\x00"); len(nal) > 0 {
			out = append(out, nal)
		}
	}
	return out
}

// hasRecoveryPoint reports whether an SEI NAL marks a point where decoding
// can start without an IDR frame (open GOPs, periodic intra refresh).
func hasRecoveryPoint(nal []byte) bool {
	b := nal[1:]
	for len(b) > 2 {
		var field [2]int // payload type, size
		for i := range field {
			for len(b) > 0 && b[0] == 0xff {
				field[i] += 255
				b = b[1:]
			}
			if len(b) == 0 {
				return false
			}
			field[i] += int(b[0])
			b = b[1:]
		}
		if field[0] == 6 {
			return true
		}
		if field[1] > len(b) {
			return false
		}
		b = b[field[1]:]
	}
	return false
}

var aacRates = []int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

func isADTS(b []byte) bool { return len(b) >= 7 && b[0] == 0xff && b[1]&0xf6 == 0xf0 }

// audio parses the ADTS frames of a PES packet. Frames may continue in the
// next one; the timestamp belongs to the first frame that starts in data.
func (s *tsStream) audio(data []byte, pts int64, timed bool, clock *tsTimeline) error {
	t := s.track
	carried := len(s.adts)
	s.adts = append(s.adts, data...)
	b, pos := s.adts, 0
	defer func() { s.adts = append(s.adts[:0], b[pos:]...) }()

	for len(b)-pos >= 7 {
		f := b[pos:]
		if !isADTS(f) {
			next := bytes.IndexByte(f[1:], 0xff)
			if next < 0 {
				pos = len(b)
				return nil
			}
			pos += 1 + next
			continue
		}
		hdr := 7
		if f[1]&1 == 0 {
			hdr = 9 // with CRC
		}
		n := int(f[3]&3)<<11 | int(f[4])<<3 | int(f[5]>>5)
		rate, channels := int(f[2]>>2&15), int(f[2]&1)<<2|int(f[3]>>6)
		if n < hdr || rate >= len(aacRates) {
			pos++
			continue
		}
		if channels == 0 || f[6]&3 != 0 {
			return fmt.Errorf("%w: unusual ADTS framing", ErrUnsupported)
		}
		if n > len(f) {
			return nil
		}
		config := []byte{(f[2]>>6+1)<<3 | byte(rate)>>1, byte(rate)<<7 | byte(channels)<<3}
		if t.CodecPrivate == nil {
			t.CodecPrivate = config
			t.SampleRate, t.Timescale = float64(aacRates[rate]), uint32(aacRates[rate])
			t.Channels = channels
			if channels == 7 {
				t.Channels = 8
			}
		} else if !bytes.Equal(config, t.CodecPrivate) {
			return fmt.Errorf("%w: the audio configuration changes mid-stream", ErrUnsupported)
		}

		if timed && pos >= carried {
			timed = false
			scaleTo := int64(t.Timescale)
			expected := int64(-1)
			if s.hasNext {
				expected = scale(s.next, tsClock, scaleTo)
			}
			at := scale(clock.at(pts, expected), scaleTo, tsClock)
			// Frames are exactly 1024 samples, so only a real gap moves the
			// clock; rounding to 90 kHz and small overlaps do not.
			if !s.hasNext {
				s.next, s.hasNext = at, true
			} else if at > s.next+2048 {
				t.Samples[len(t.Samples)-1].Dur += uint32(at - s.next)
				s.next = at
			}
		}
		if s.hasNext {
			body := f[hdr:n]
			t.Samples = append(t.Samples, Sample{Offset: s.size, Size: uint32(len(body)), DTS: s.next, Dur: 1024, Key: true})
			s.next += 1024
			if err := s.write(body); err != nil {
				return err
			}
		}
		pos += n
	}
	return nil
}

// writePacked handles a segment of raw ADTS frames after an ID3 tag with the
// segment's timestamp.
func (d *SegmentDemuxer) writePacked(seg []byte) error {
	var pts int64
	timed := false
	for len(seg) > 10 && string(seg[:3]) == "ID3" {
		n := 10 + int(seg[6]&127)<<21 + int(seg[7]&127)<<14 + int(seg[8]&127)<<7 + int(seg[9]&127)
		tag := seg[:min(n, len(seg))]
		const owner = "com.apple.streaming.transportStreamTimestamp\x00"
		if i := bytes.Index(tag, []byte(owner)); i >= 0 && len(tag) >= i+len(owner)+8 {
			pts, timed = int64(be.Uint64(tag[i+len(owner):])&(1<<33-1)), true
		}
		seg = seg[len(tag):]
	}
	if len(seg) > 0 && !isADTS(seg) {
		return fmt.Errorf("%w: packed audio is not AAC", ErrUnsupported)
	}
	if d.packed == nil {
		s, err := d.newStream(&Track{Kind: Audio, Codec: "aac"})
		if err != nil {
			return err
		}
		d.packed = s
		timed = true // without a tag the stream starts at zero
	}
	return d.packed.audio(seg, pts, timed, &d.clock)
}

// Tracks ends the stream and returns its tracks, video first.
func (d *SegmentDemuxer) Tracks() ([]*Track, error) {
	var out []*Track
	for _, s := range d.order {
		if err := d.flushPES(s); err != nil {
			return nil, err
		}
		if len(s.es) > 0 {
			if err := s.unit(0, len(s.es)); err != nil {
				return nil, err
			}
			s.es = nil
		}
		if err := s.w.Flush(); err != nil {
			return nil, err
		}
		t := s.track
		if len(t.Samples) == 0 {
			continue
		}
		if t.Kind == Video {
			t.Samples[len(t.Samples)-1].Dur = uint32(s.lastDur)
			if err := describeH264(t, s.sps, s.pps); err != nil {
				return nil, err
			}
		} else {
			t.stsd = audioDescription(t)
		}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no audio or video in the segments", ErrUnsupported)
	}
	slices.SortStableFunc(out, func(a, b *Track) int { return int(a.Kind) - int(b.Kind) })
	return out, nil
}
