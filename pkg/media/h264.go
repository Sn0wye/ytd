package media

import (
	"bytes"
	"fmt"
	"math/bits"
)

// bitReader reads an RBSP bit by bit. Reading past the end yields zeros.
type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) bit() uint {
	i := r.pos >> 3
	if i >= len(r.b) {
		r.pos++
		return 0
	}
	v := r.b[i] >> (7 - r.pos&7) & 1
	r.pos++
	return uint(v)
}

func (r *bitReader) bits(n int) (v uint) {
	for range n {
		v = v<<1 | r.bit()
	}
	return v
}

// ue reads an unsigned Exp-Golomb number.
func (r *bitReader) ue() uint {
	zeros := 0
	for r.bit() == 0 {
		if zeros++; zeros > 32 {
			return 0
		}
	}
	return 1<<zeros - 1 + r.bits(zeros)
}

func (r *bitReader) se() int {
	v := r.ue()
	if v&1 == 1 {
		return int(v+1) / 2
	}
	return -int(v / 2)
}

// spsInfo is what a container needs to know from an H.264 SPS.
type spsInfo struct {
	width, height          int
	chroma, luma8, chroma8 uint // chroma_format_idc and bit depths minus 8
	high                   bool // profile with explicit chroma format
	sarW, sarH             uint // pixel aspect ratio, 0 if not given
}

func parseSPS(nal []byte) (spsInfo, error) {
	i := spsInfo{chroma: 1}
	if len(nal) < 4 {
		return i, fmt.Errorf("h264: short SPS")
	}
	// Drop the emulation prevention bytes (00 00 03 -> 00 00).
	r := &bitReader{b: bytes.ReplaceAll(nal[4:], []byte{0, 0, 3}, []byte{0, 0})}
	separatePlanes := false
	r.ue() // id
	switch nal[1] {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		i.high = true
		if i.chroma = r.ue(); i.chroma == 3 {
			separatePlanes = r.bit() == 1
		}
		i.luma8, i.chroma8 = r.ue(), r.ue()
		r.bit()
		if r.bit() == 1 { // scaling matrices
			n := 8
			if i.chroma == 3 {
				n = 12
			}
			for l := range n {
				if r.bit() == 0 {
					continue
				}
				size, last, next := 16, 8, 8
				if l >= 6 {
					size = 64
				}
				for range size {
					if next != 0 {
						next = (last + r.se() + 256) % 256
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	r.ue() // log2_max_frame_num
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.bit()
		r.se()
		r.se()
		for n := min(r.ue(), 255); n > 0; n-- {
			r.se()
		}
	}
	r.ue() // max_num_ref_frames
	r.bit()
	w, h := int(r.ue()+1)*16, int(r.ue()+1)*16
	frameOnly := int(r.bit())
	if h *= 2 - frameOnly; frameOnly == 0 {
		r.bit()
	}
	r.bit()
	if r.bit() == 1 { // cropping
		cx, cy := 1, 2-frameOnly
		if !separatePlanes && (i.chroma == 1 || i.chroma == 2) {
			cx = 2
		}
		if !separatePlanes && i.chroma == 1 {
			cy *= 2
		}
		left, right, top, bottom := int(r.ue()), int(r.ue()), int(r.ue()), int(r.ue())
		w -= (left + right) * cx
		h -= (top + bottom) * cy
	}
	if w <= 0 || h <= 0 || w > 1<<15 || h > 1<<15 {
		return i, fmt.Errorf("h264: bad picture size %dx%d", w, h)
	}
	i.width, i.height = w, h
	if r.bit() == 1 && r.bit() == 1 { // VUI with an aspect ratio
		table := [][2]uint{{}, {1, 1}, {12, 11}, {10, 11}, {16, 11}, {40, 33}, {24, 11}, {20, 11}, {32, 11},
			{80, 33}, {18, 11}, {15, 11}, {64, 33}, {160, 99}, {4, 3}, {3, 2}, {2, 1}}
		if idc := r.bits(8); idc == 255 {
			i.sarW, i.sarH = r.bits(16), r.bits(16)
		} else if int(idc) < len(table) {
			i.sarW, i.sarH = table[idc][0], table[idc][1]
		}
	}
	return i, nil
}

// describeH264 fills in the size, codec configuration and MP4 sample
// description of a track from its parameter sets.
func describeH264(t *Track, sps, pps [][]byte) error {
	if len(sps) == 0 || len(pps) == 0 {
		return fmt.Errorf("h264: no parameter sets in the stream")
	}
	info, err := parseSPS(sps[0])
	if err != nil {
		return err
	}
	t.Width, t.Height = info.width, info.height
	sps, pps = sps[:min(len(sps), 31)], pps[:min(len(pps), 255)]

	var c boxWriter // avcC payload
	c.u8(1)
	c.Write(sps[0][1:4])
	c.u8(0xff) // 4-byte lengths
	c.u8(0xe0 | uint8(len(sps)))
	for _, s := range sps {
		c.u16(uint16(len(s)))
		c.Write(s)
	}
	c.u8(uint8(len(pps)))
	for _, s := range pps {
		c.u16(uint16(len(s)))
		c.Write(s)
	}
	if info.high {
		c.u8(0xfc | uint8(info.chroma))
		c.u8(0xf8 | uint8(info.luma8))
		c.u8(0xf8 | uint8(info.chroma8))
		c.u8(0)
	}
	t.CodecPrivate = c.Bytes()

	t.stsd = sampleDescription("avc1", func(w *boxWriter) {
		w.zeros(16)
		w.u16(uint16(t.Width))
		w.u16(uint16(t.Height))
		w.u32(72 << 16)
		w.u32(72 << 16)
		w.u32(0)
		w.u16(1) // frames per sample
		w.zeros(32)
		w.u16(24) // depth
		w.u16(0xffff)
		w.box("avcC", func() { w.Write(t.CodecPrivate) })
		if info.sarW != 0 && info.sarH != 0 && info.sarW != info.sarH {
			w.box("pasp", func() {
				w.u32(uint32(info.sarW))
				w.u32(uint32(info.sarH))
			})
		}
	})
	return nil
}

func sampleDescription(typ string, body func(w *boxWriter)) []byte {
	var w boxWriter
	w.fullBox("stsd", 0, 0, func() {
		w.u32(1)
		w.box(typ, func() {
			w.zeros(6)
			w.u16(1) // data reference index
			body(&w)
		})
	})
	return w.Bytes()
}

// audioDescription builds the MP4 sample description of an AAC track.
func audioDescription(t *Track) []byte {
	var total, top uint64
	for _, s := range t.Samples {
		total, top = total+uint64(s.Size), max(top, uint64(s.Size))
	}
	hi, rate := bits.Mul64(total*8, uint64(t.Timescale))
	if d := uint64(max(t.Duration(), 1)); hi < d {
		rate, _ = bits.Div64(hi, rate, d)
	}
	return sampleDescription("mp4a", func(w *boxWriter) {
		w.zeros(8)
		w.u16(uint16(t.Channels))
		w.u16(16) // sample size
		w.u32(0)
		w.u32(uint32(t.SampleRate) << 16)
		w.fullBox("esds", 0, 0, func() {
			n := len(t.CodecPrivate)
			w.Write([]byte{0x03, byte(23 + n), 0, 1, 0})    // ES_Descriptor
			w.Write([]byte{0x04, byte(15 + n), 0x40, 0x15}) // DecoderConfig: AAC audio
			w.u8(uint8(top >> 16))
			w.u16(uint16(top))
			w.u32(uint32(rate))
			w.u32(uint32(rate))
			w.u8(0x05)
			w.u8(uint8(n))
			w.Write(t.CodecPrivate)
			w.Write([]byte{0x06, 1, 2}) // SLConfig: MP4
		})
	})
}
