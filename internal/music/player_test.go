package music

import (
	"bytes"
	"encoding/binary"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func u32(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}

// buildTestM4A makes a minimal faststart m4a: ftyp, moov with the
// sample table, mdat with the given AAC frames in one chunk.
func buildTestM4A(frames [][]byte) []byte {
	ftyp := box("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42"))
	buildMoov := func(chunkOffset uint32) []byte {
		// mp4a entry: 28-byte AudioSampleEntry + esds.
		mp4aBody := make([]byte, 28)
		binary.BigEndian.PutUint16(mp4aBody[16:18], 2)
		binary.BigEndian.PutUint32(mp4aBody[24:28], 44100<<16)
		// esds: version/flags + 0x03{0x04{0x05 ASC}} minimal walk:
		// tag 0x05 payload = AAC LC, 44100 (index 4), 2ch.
		asc := []byte{0x12, 0x10}
		esdsPayload := []byte{0, 0, 0, 0, 0x03, 0x80, 0x80, 0x80, 22, 0, 1, 0, 0x04, 0x80, 0x80, 0x80, 14, 0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x05, 0x80, 0x80, 0x80, 2, asc[0], asc[1], 0x06, 0x80, 0x80, 0x80, 1, 2}
		mp4a := box("mp4a", append(mp4aBody, box("esds", esdsPayload)...))
		stsd := box("stsd", append(append(u32(0), u32(1)...), mp4a...))
		stts := box("stts", append(append(append(u32(0), u32(1)...), u32(uint32(len(frames)))...), u32(1024)...))
		stsc := box("stsc", append(append(append(append(u32(0), u32(1)...), u32(1)...), u32(uint32(len(frames)))...), u32(1)...))
		stszPayload := append(append(u32(0), u32(0)...), u32(uint32(len(frames)))...)
		for _, f := range frames {
			stszPayload = append(stszPayload, u32(uint32(len(f)))...)
		}
		stsz := box("stsz", stszPayload)
		stco := box("stco", append(append(u32(0), u32(1)...), u32(chunkOffset)...))
		stbl := box("stbl", bytes.Join([][]byte{stsd, stts, stsc, stsz, stco}, nil))
		minf := box("minf", stbl)
		mdhd := make([]byte, 24)
		binary.BigEndian.PutUint32(mdhd[12:16], 44100)
		mdia := box("mdia", append(box("mdhd", mdhd), minf...))
		trak := box("trak", mdia)
		return box("moov", trak)
	}
	moov := buildMoov(0)
	mdatHeader := 8
	chunkOffset := uint32(len(ftyp) + len(moov) + mdatHeader)
	moov = buildMoov(chunkOffset)
	var mdatPayload []byte
	for _, f := range frames {
		mdatPayload = append(mdatPayload, f...)
	}
	return bytes.Join([][]byte{ftyp, moov, box("mdat", mdatPayload)}, nil)
}

func TestParseMoovSynthetic(t *testing.T) {
	frames := [][]byte{{1, 2, 3, 4, 5}, {6, 7, 8}, {9, 10, 11, 12}}
	data := buildTestM4A(frames)
	moov, end, err := locateMoov(data)
	if err != nil {
		t.Fatal(err)
	}
	if end > int64(len(data)) {
		t.Fatalf("moov end %d beyond file %d", end, len(data))
	}
	d, err := parseMoov(data[moov.start:moov.end])
	if err != nil {
		t.Fatal(err)
	}
	if d.sampleRate != 44100 || d.channels != 2 || d.profile != 2 {
		t.Fatalf("demux = rate %d ch %d profile %d", d.sampleRate, d.channels, d.profile)
	}
	if len(d.samples) != 3 {
		t.Fatalf("samples %d", len(d.samples))
	}
	for i, f := range frames {
		s := d.samples[i]
		if !bytes.Equal(data[s.offset:s.offset+int64(s.size)], f) {
			t.Fatalf("sample %d bytes mismatch", i)
		}
	}
	hdr, err := d.adtsHeader(100)
	if err != nil {
		t.Fatal(err)
	}
	if hdr[0] != 0xff || hdr[1]&0xf6 != 0xf0 {
		t.Fatalf("bad ADTS sync % x", hdr)
	}
	frameLen := int(hdr[3]&0x03)<<11 | int(hdr[4])<<3 | int(hdr[5])>>5
	if frameLen != 107 {
		t.Fatalf("ADTS frame length %d, want 107", frameLen)
	}
}

func TestResampler441To48(t *testing.T) {
	r := newResampler(44100, 48000)
	// 1 s of 440 Hz sine, fed in chunks.
	var in []byte
	for i := 0; i < 44100; i++ {
		v := int16(0.5 * 32767 * math.Sin(2*math.Pi*440*float64(i)/44100))
		in = append(in, byte(v), byte(v>>8), byte(v), byte(v>>8))
	}
	var out []byte
	for off := 0; off < len(in); off += 4096 {
		end := off + 4096
		if end > len(in) {
			end = len(in)
		}
		out = append(out, r.process(in[off:end], false)...)
	}
	out = append(out, r.process(nil, true)...)
	frames := len(out) / 4
	if frames < 47900 || frames > 48100 {
		t.Fatalf("output frames %d, want ~48000", frames)
	}
	peak := 0
	for i := 0; i+3 < len(out); i += 4 {
		v := int(int16(uint16(out[i]) | uint16(out[i+1])<<8))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	if peak < 14000 || peak > 17500 {
		t.Fatalf("peak %d, want ~16384", peak)
	}
}

// Fake faad consumes ADTS stdin and emits a 0.5 s 44.1 kHz WAV;
// fake aplay captures the 48 kHz PCM. Verifies the whole local
// pipeline: Range fetch, demux, ADTS wrap, decode, resample, sink,
// finished callback.
func TestLocalPlayerPipelineAndFinish(t *testing.T) {
	dir := t.TempDir()
	adtsFile := filepath.Join(dir, "adts")
	pcmFile := filepath.Join(dir, "pcm")
	faadScript := "#!/usr/bin/env python3\n" +
		"import sys,struct,math\n" +
		"data=sys.stdin.buffer.read()\n" +
		"open(" + strconv(adtsFile) + ",'wb').write(data)\n" +
		"frames=22050\n" +
		"pcm=bytearray()\n" +
		"for i in range(frames):\n" +
		"    v=int(0.5*32767*math.sin(2*math.pi*440*i/44100))\n" +
		"    pcm+=struct.pack('<hh',v,v)\n" +
		"hdr=b'RIFF'+struct.pack('<I',36+len(pcm))+b'WAVEfmt '+struct.pack('<IHHIIHH',16,1,2,44100,44100*4,4,16)+b'data'+struct.pack('<I',len(pcm))\n" +
		"sys.stdout.buffer.write(hdr+pcm)\n"
	if err := os.WriteFile(filepath.Join(dir, "faad"), []byte(faadScript), 0o755); err != nil {
		t.Fatal(err)
	}
	aplayScript := "#!/bin/sh\nexec cat > " + pcmFile + "\n"
	if err := os.WriteFile(filepath.Join(dir, "aplay"), []byte(aplayScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XIAOYA_PLAYBACK_SINK", "aplay")
	t.Setenv("XIAOYA_FAAD_PATH", filepath.Join(dir, "faad"))

	frames := make([][]byte, 22)
	for i := range frames {
		frames[i] = bytes.Repeat([]byte{byte(i)}, 200)
	}
	m4a := buildTestM4A(frames)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/track.m4a" {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "track.m4a", time.Time{}, bytes.NewReader(m4a))
	}))
	defer srv.Close()

	finished := make(chan error, 1)
	p := NewLocalPlayer(true)
	p.SetCallbacks(nil, nil, func(trackID string, gen uint64, pos float64, err error) {
		if trackID != "t1" || gen != 7 {
			t.Errorf("finished handshake track=%q gen=%d", trackID, gen)
		}
		finished <- err
	})
	p.Play(srv.URL, Track{ID: "t1", DurationSeconds: 1}, 7, 0, false)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("finished with error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("track never finished")
	}
	if p.IsActive() {
		t.Fatal("player still active after finish")
	}
	adts, err := os.ReadFile(adtsFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(adts) != 22*(200+7) {
		t.Fatalf("ADTS bytes %d, want %d", len(adts), 22*207)
	}
	if adts[0] != 0xff || adts[1]&0xf6 != 0xf0 {
		t.Fatalf("ADTS sync missing: % x", adts[:4])
	}
	pcm, err := os.ReadFile(pcmFile)
	if err != nil {
		t.Fatal(err)
	}
	gotFrames := len(pcm) / 4
	if gotFrames < 23500 || gotFrames > 24500 {
		t.Fatalf("sink frames %d, want ~24000 (0.5s at 48k)", gotFrames)
	}
	if !strings.Contains(string(pcm), "") { // keep strings import if unused elsewhere
		t.Fatal()
	}
}

func strconv(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "") + "'"
}
