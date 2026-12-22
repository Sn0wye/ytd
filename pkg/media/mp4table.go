package media

import (
	"errors"
	"slices"
)

// parseSampleTable reads the sample tables of a progressive MP4 track into
// t.Samples. Fragmented files have empty tables, which leaves it untouched.
func parseSampleTable(t *Track, stbl []byte) error {
	list, err := boxes(stbl)
	if err != nil {
		return err
	}
	// table returns the entries of a full box holding a count and then
	// entries of width bytes, clipped to what is there.
	table := func(typ string, width int) (rows [][]byte, version byte, ok bool) {
		for _, x := range list {
			if x.typ != typ || len(x.data) < 8 {
				continue
			}
			n := min(int64(be.Uint32(x.data[4:])), int64(len(x.data)-8)/int64(width))
			rows = make([][]byte, n)
			for i := range rows {
				rows[i] = x.data[8+i*width:][:width]
			}
			return rows, x.data[0], true
		}
		return nil, 0, false
	}
	short := errors.New("mp4: incomplete sample table")

	var sizes []uint32
	for _, x := range list {
		if x.typ != "stsz" || len(x.data) < 12 {
			continue
		}
		fixed, n := be.Uint32(x.data[4:]), int(be.Uint32(x.data[8:]))
		if fixed == 0 && n > (len(x.data)-12)/4 || n > 1<<26 {
			return short
		}
		sizes = make([]uint32, n)
		for i := range sizes {
			if sizes[i] = fixed; fixed == 0 {
				sizes[i] = be.Uint32(x.data[12+4*i:])
			}
		}
	}
	n := len(sizes)
	if n == 0 {
		return nil
	}
	samples := make([]Sample, n)

	// Decode times.
	stts, _, _ := table("stts", 8)
	i, dts := 0, int64(0)
	for _, e := range stts {
		dur := be.Uint32(e[4:])
		for c := be.Uint32(e); c > 0 && i < n; c-- {
			samples[i].DTS, samples[i].Dur, samples[i].Size = dts, dur, sizes[i]
			dts += int64(dur)
			i++
		}
	}
	if i < n {
		return short
	}

	// Composition offsets.
	ctts, _, _ := table("ctts", 8)
	i = 0
	for _, e := range ctts {
		for c := be.Uint32(e); c > 0 && i < n; c-- {
			samples[i].CTO = int32(be.Uint32(e[4:]))
			i++
		}
	}

	// Positions: chunks of consecutive samples.
	chunks, _, _ := table("stco", 4)
	wide, _, isWide := table("co64", 8)
	if isWide {
		chunks = wide
	}
	stsc, _, _ := table("stsc", 12)
	i = 0
	for r, e := range stsc {
		first, per := int64(be.Uint32(e)), be.Uint32(e[4:])
		if be.Uint32(e[8:]) != 1 {
			return errors.New("mp4: track changes its codec configuration")
		}
		end := int64(len(chunks)) + 1
		if r+1 < len(stsc) {
			end = min(end, int64(be.Uint32(stsc[r+1])))
		}
		for ch := max(first, 1); ch < end && i < n; ch++ {
			var off int64
			if isWide {
				off = int64(be.Uint64(chunks[ch-1]))
			} else {
				off = int64(be.Uint32(chunks[ch-1]))
			}
			for c := uint32(0); c < per && i < n; c++ {
				samples[i].Offset = off
				off += int64(sizes[i])
				i++
			}
		}
	}
	if i < n {
		return short
	}

	// Keyframes; no table means every sample is one.
	if stss, _, ok := table("stss", 4); ok {
		for _, e := range stss {
			if k := be.Uint32(e); k >= 1 && int64(k) <= int64(n) {
				samples[k-1].Key = true
			}
		}
	} else {
		for i := range samples {
			samples[i].Key = true
		}
	}
	t.Samples = slices.Clip(samples)
	return nil
}
