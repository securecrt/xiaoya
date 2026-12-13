package music

import (
	"encoding/binary"
	"fmt"
)

// mp4Demux is the parsed sample table of an AAC-in-MP4 (m4a) file:
// enough to locate every AAC frame by byte offset and to wrap it in
// an ADTS header for the faad decoder. The service serves the
// upstream m4a untouched; all container handling lives here.
//
// Soda Music files put moov before mdat (faststart), so a streaming
// reader can parse the table from the first bytes and then feed
// frames as the body arrives.
type mp4Demux struct {
	sampleRate int
	channels   int
	profile    int // AAC AudioObjectType (2 = LC)
	samples    []mp4Sample
	// durationSeconds from the sample table (sum of stts deltas /
	// timescale); zero when the table does not say.
	durationSeconds float64
}

type mp4Sample struct {
	offset int64
	size   int
}

var adtsSampleRates = []int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

func (d *mp4Demux) adtsHeader(frameLen int) ([7]byte, error) {
	srIndex := -1
	for i, sr := range adtsSampleRates {
		if sr == d.sampleRate {
			srIndex = i
			break
		}
	}
	if srIndex < 0 {
		return [7]byte{}, fmt.Errorf("music demux: unsupported sample rate %d", d.sampleRate)
	}
	profile := d.profile - 1 // ADTS stores AudioObjectType-1
	if profile < 0 || profile > 3 {
		profile = 1 // AAC LC
	}
	channels := d.channels
	if channels < 1 || channels > 7 {
		channels = 2
	}
	total := frameLen + 7
	var h [7]byte
	h[0] = 0xff
	h[1] = 0xf1 // sync, MPEG-4, no CRC
	h[2] = byte(profile<<6 | srIndex<<2 | channels>>2)
	h[3] = byte(channels<<6 | total>>11)
	h[4] = byte(total >> 3)
	h[5] = byte(total<<5 | 0x1f)
	h[6] = 0xfc
	return h, nil
}

// box is one MP4 box header located inside a byte slice.
type mp4Box struct {
	typ   string
	start int // payload start
	end   int // one past payload end
}

func parseBoxes(buf []byte, base int) ([]mp4Box, error) {
	var out []mp4Box
	off := 0
	for off+8 <= len(buf) {
		size := int(binary.BigEndian.Uint32(buf[off : off+4]))
		typ := string(buf[off+4 : off+8])
		header := 8
		if size == 1 {
			if off+16 > len(buf) {
				return nil, fmt.Errorf("music demux: truncated largesize box %s", typ)
			}
			size = int(binary.BigEndian.Uint64(buf[off+8 : off+16]))
			header = 16
		} else if size == 0 {
			size = len(buf) - off
		}
		if size < header || off+size > len(buf) {
			return nil, fmt.Errorf("music demux: box %s size %d out of range", typ, size)
		}
		out = append(out, mp4Box{typ: typ, start: base + off + header, end: base + off + size})
		off += size
	}
	return out, nil
}

func findBox(buf []byte, boxes []mp4Box, typ string) (mp4Box, bool) {
	for _, b := range boxes {
		if b.typ == typ {
			return b, true
		}
	}
	return mp4Box{}, false
}

// parseMoov parses a complete moov box payload (buf[0] is the first
// payload byte; absolute file offsets in stco are used as-is).
// Iterates all trak boxes so cover-art or video tracks preceding the
// audio track do not cause demux failure.
func parseMoov(buf []byte) (*mp4Demux, error) {
	top, err := parseBoxes(buf, 0)
	if err != nil {
		return nil, err
	}
	var lastErr error
	foundTrak := false
	for _, box := range top {
		if box.typ != "trak" {
			continue
		}
		foundTrak = true
		d, err := parseAudioTrak(buf, box)
		if err == nil {
			return d, nil
		}
		lastErr = err
	}
	if !foundTrak {
		return nil, fmt.Errorf("music demux: no trak")
	}
	return nil, lastErr
}

func parseAudioTrak(buf []byte, trak mp4Box) (*mp4Demux, error) {
	d := &mp4Demux{profile: 2, channels: 2}

	// Walk trak > mdia > minf > stbl, collecting mdhd timescale on
	// the way for the duration.
	var timescale uint32
	var stbl mp4Box
	node := trak
	for _, want := range []string{"mdia", "minf", "stbl"} {
		children, err := parseBoxes(buf[node.start:node.end], node.start)
		if err != nil {
			return nil, err
		}
		if want == "minf" {
			if mdhd, ok := findBox(buf, children, "mdhd"); ok && mdhd.end-mdhd.start >= 20 {
				version := buf[mdhd.start]
				if version == 1 && mdhd.end-mdhd.start >= 32 {
					timescale = binary.BigEndian.Uint32(buf[mdhd.start+20 : mdhd.start+24])
				} else {
					timescale = binary.BigEndian.Uint32(buf[mdhd.start+12 : mdhd.start+16])
				}
			}
		}
		next, ok := findBox(buf, children, want)
		if !ok {
			return nil, fmt.Errorf("music demux: no %s", want)
		}
		node = next
		if want == "stbl" {
			stbl = next
		}
	}
	children, err := parseBoxes(buf[stbl.start:stbl.end], stbl.start)
	if err != nil {
		return nil, err
	}

	// stsd > mp4a: channels + sample rate, esds for the exact
	// AudioSpecificConfig when present.
	if stsd, ok := findBox(buf, children, "stsd"); ok {
		if err := d.parseStsd(buf, stsd); err != nil {
			return nil, err
		}
	}
	if d.sampleRate == 0 {
		return nil, fmt.Errorf("music demux: no sample rate in stsd")
	}

	// stts: total duration.
	if stts, ok := findBox(buf, children, "stts"); ok && timescale > 0 {
		p := buf[stts.start:stts.end]
		if len(p) >= 8 {
			count := int(binary.BigEndian.Uint32(p[4:8]))
			var total uint64
			for i := 0; i < count && 8+i*8+8 <= len(p); i++ {
				n := binary.BigEndian.Uint32(p[8+i*8 : 12+i*8])
				delta := binary.BigEndian.Uint32(p[12+i*8 : 16+i*8])
				total += uint64(n) * uint64(delta)
			}
			d.durationSeconds = float64(total) / float64(timescale)
		}
	}

	// stsz: sample sizes.
	stsz, ok := findBox(buf, children, "stsz")
	if !ok {
		return nil, fmt.Errorf("music demux: no stsz")
	}
	p := buf[stsz.start:stsz.end]
	if len(p) < 12 {
		return nil, fmt.Errorf("music demux: short stsz")
	}
	fixedSize := int(binary.BigEndian.Uint32(p[4:8]))
	count := int(binary.BigEndian.Uint32(p[8:12]))
	if count <= 0 || count > 1_000_000 {
		return nil, fmt.Errorf("music demux: implausible sample count %d", count)
	}
	sizes := make([]int, count)
	for i := range sizes {
		if fixedSize > 0 {
			sizes[i] = fixedSize
		} else {
			if 12+i*4+4 > len(p) {
				return nil, fmt.Errorf("music demux: short stsz entries")
			}
			sizes[i] = int(binary.BigEndian.Uint32(p[12+i*4 : 16+i*4]))
		}
		if sizes[i] <= 0 {
			return nil, fmt.Errorf("music demux: bad sample size %d", sizes[i])
		}
	}

	// stco/co64: chunk offsets.
	var chunkOffsets []int64
	if stco, ok := findBox(buf, children, "stco"); ok {
		p := buf[stco.start:stco.end]
		if len(p) < 8 {
			return nil, fmt.Errorf("music demux: short stco")
		}
		n := int(binary.BigEndian.Uint32(p[4:8]))
		for i := 0; i < n; i++ {
			if 8+i*4+4 > len(p) {
				return nil, fmt.Errorf("music demux: short stco entries")
			}
			chunkOffsets = append(chunkOffsets, int64(binary.BigEndian.Uint32(p[8+i*4:12+i*4])))
		}
	} else if co64, ok := findBox(buf, children, "co64"); ok {
		p := buf[co64.start:co64.end]
		if len(p) < 8 {
			return nil, fmt.Errorf("music demux: short co64")
		}
		n := int(binary.BigEndian.Uint32(p[4:8]))
		for i := 0; i < n; i++ {
			if 8+i*8+8 > len(p) {
				return nil, fmt.Errorf("music demux: short co64 entries")
			}
			chunkOffsets = append(chunkOffsets, int64(binary.BigEndian.Uint64(p[8+i*8:16+i*8])))
		}
	} else {
		return nil, fmt.Errorf("music demux: no stco/co64")
	}

	// stsc: samples per chunk runs.
	type stscEntry struct{ firstChunk, samplesPerChunk int }
	var stsc []stscEntry
	if box, ok := findBox(buf, children, "stsc"); ok {
		p := buf[box.start:box.end]
		if len(p) < 8 {
			return nil, fmt.Errorf("music demux: short stsc")
		}
		n := int(binary.BigEndian.Uint32(p[4:8]))
		for i := 0; i < n; i++ {
			if 8+i*12+12 > len(p) {
				return nil, fmt.Errorf("music demux: short stsc entries")
			}
			stsc = append(stsc, stscEntry{
				firstChunk:      int(binary.BigEndian.Uint32(p[8+i*12 : 12+i*12])),
				samplesPerChunk: int(binary.BigEndian.Uint32(p[12+i*12 : 16+i*12])),
			})
		}
	}
	if len(stsc) == 0 {
		return nil, fmt.Errorf("music demux: no stsc")
	}

	d.samples = make([]mp4Sample, 0, count)
	sampleIdx := 0
	for chunkIdx, chunkOff := range chunkOffsets {
		perChunk := 0
		for _, e := range stsc {
			if e.firstChunk <= chunkIdx+1 {
				perChunk = e.samplesPerChunk
			}
		}
		if perChunk <= 0 {
			return nil, fmt.Errorf("music demux: chunk %d has no stsc entry", chunkIdx)
		}
		off := chunkOff
		for j := 0; j < perChunk && sampleIdx < count; j++ {
			d.samples = append(d.samples, mp4Sample{offset: off, size: sizes[sampleIdx]})
			off += int64(sizes[sampleIdx])
			sampleIdx++
		}
	}
	if sampleIdx != count {
		return nil, fmt.Errorf("music demux: sample table covers %d of %d samples", sampleIdx, count)
	}
	return d, nil
}

func (d *mp4Demux) parseStsd(buf []byte, stsd mp4Box) error {
	p := buf[stsd.start:stsd.end]
	if len(p) < 8 {
		return fmt.Errorf("music demux: short stsd")
	}
	entries, err := parseBoxes(p[8:], stsd.start+8)
	if err != nil {
		return err
	}
	mp4a, ok := findBox(buf, entries, "mp4a")
	if !ok {
		return fmt.Errorf("music demux: no mp4a entry")
	}
	body := buf[mp4a.start:mp4a.end]
	// AudioSampleEntry: 6 reserved + 2 dataref + 8 reserved +
	// 2 channels + 2 samplesize + 2 predef + 2 reserved +
	// 4 samplerate (16.16 fixed).
	if len(body) < 28 {
		return fmt.Errorf("music demux: short mp4a")
	}
	d.channels = int(binary.BigEndian.Uint16(body[16:18]))
	d.sampleRate = int(binary.BigEndian.Uint32(body[24:28]) >> 16)
	// Nested boxes (esds) follow the AudioSampleEntry header:
	// version 0 = 28 bytes, version 1 = 44 bytes (+16), version 2 = 64 bytes (+36).
	hdrLen := 28
	switch binary.BigEndian.Uint16(body[8:10]) {
	case 1:
		if len(body) >= 44 {
			hdrLen = 44
		}
	case 2:
		if len(body) >= 64 {
			hdrLen = 64
		}
	}
	for off := hdrLen; off+8 <= len(body); {
		size := int(binary.BigEndian.Uint32(body[off : off+4]))
		if size < 8 || off+size > len(body) {
			break
		}
		if string(body[off+4:off+8]) == "esds" {
			d.parseEsds(body[off+8 : off+size])
		}
		off += size
	}
	return nil
}

// parseEsds extracts the AudioSpecificConfig (descriptor tag 0x05)
// from an esds payload: audioObjectType(5) samplingFrequencyIndex(4)
// channelConfiguration(4). Best-effort; mp4a fields already cover
// the common case.
func (d *mp4Demux) parseEsds(p []byte) {
	// Skip version/flags, then walk descriptors.
	i := 4
	for i+2 <= len(p) {
		tag := p[i]
		i++
		// Descriptor length: variable 7-bit chunks.
		length := 0
		for i < len(p) {
			b := p[i]
			i++
			length = length<<7 | int(b&0x7f)
			if b&0x80 == 0 {
				break
			}
		}
		if length < 0 || i+length > len(p) {
			return
		}
		if tag == 0x05 && length >= 2 {
			asc := p[i : i+length]
			d.profile = int(asc[0] >> 3)
			srIndex := int(asc[0]&0x07)<<1 | int(asc[1]>>7)
			if srIndex < len(adtsSampleRates) {
				d.sampleRate = adtsSampleRates[srIndex]
			}
			if ch := int(asc[1] >> 3 & 0x0f); ch > 0 {
				d.channels = ch
			}
			return
		}
		// Container descriptors nest children after fixed headers
		// (ISO 14496-1): skip exact header bytes before descending.
		if tag == 0x03 {
			// ES_Descriptor: ES_ID(2) + flags(1) + optional fields.
			end := i + length
			if i+3 > end {
				return
			}
			flags := p[i+2]
			i += 3
			if flags&0x80 != 0 { // streamDependenceFlag
				i += 2
			}
			if flags&0x40 != 0 { // URL_Flag
				if i >= end {
					return
				}
				i += 1 + int(p[i])
			}
			if flags&0x20 != 0 { // OCRstreamFlag
				i += 2
			}
			if i > end {
				return
			}
			continue
		}
		if tag == 0x04 {
			// DecoderConfigDescriptor: objectType(1) + streamType(1)
			// + bufferSizeDB(3) + maxBitrate(4) + avgBitrate(4) = 13 bytes.
			if length < 13 {
				return
			}
			i += 13
			continue
		}
		i += length
	}
}

// sampleIndexAt returns the first sample starting at or after the
// given playback position (AAC frames are 1024 samples each).
func (d *mp4Demux) sampleIndexAt(seconds float64) int {
	if seconds <= 0 || d.sampleRate <= 0 {
		return 0
	}
	idx := int(seconds * float64(d.sampleRate) / 1024)
	if idx > len(d.samples) {
		idx = len(d.samples)
	}
	return idx
}
