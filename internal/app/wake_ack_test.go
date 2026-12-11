package app

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

// Stock prompts arrive as assorted WAVs (44.1k stereo awake,
// 16k stereo, ogg converted); the decoder must land them at the
// 24 kHz mono playback rate with the right duration.
func TestDecodeWAVToPlaybackPCM(t *testing.T) {
	makeWAV := func(rate, channels, frames int) []byte {
		data := make([]byte, frames*channels*2)
		for i := 0; i < frames; i++ {
			v := int16(10000 * math.Sin(float64(i)/10))
			for ch := 0; ch < channels; ch++ {
				binary.LittleEndian.PutUint16(data[(i*channels+ch)*2:], uint16(v))
			}
		}
		out := make([]byte, 44+len(data))
		copy(out[0:4], "RIFF")
		binary.LittleEndian.PutUint32(out[4:8], uint32(36+len(data)))
		copy(out[8:12], "WAVE")
		copy(out[12:16], "fmt ")
		binary.LittleEndian.PutUint32(out[16:20], 16)
		binary.LittleEndian.PutUint16(out[20:22], 1)
		binary.LittleEndian.PutUint16(out[22:24], uint16(channels))
		binary.LittleEndian.PutUint32(out[24:28], uint32(rate))
		binary.LittleEndian.PutUint32(out[28:32], uint32(rate*channels*2))
		binary.LittleEndian.PutUint16(out[32:34], uint16(channels*2))
		binary.LittleEndian.PutUint16(out[34:36], 16)
		copy(out[36:40], "data")
		binary.LittleEndian.PutUint32(out[40:44], uint32(len(data)))
		copy(out[44:], data)
		return out
	}
	for _, tc := range []struct{ rate, ch, frames int }{
		{44100, 2, 44100}, {16000, 2, 16000}, {24000, 1, 24000},
	} {
		pcm, dur, err := decodeWAVToPlaybackPCM(makeWAV(tc.rate, tc.ch, tc.frames))
		if err != nil {
			t.Fatalf("rate=%d: %v", tc.rate, err)
		}
		if len(pcm) != 48000 {
			t.Fatalf("rate=%d: pcm=%d bytes, want 48000 (1s @24k mono)", tc.rate, len(pcm))
		}
		if dur < 990*time.Millisecond || dur > 1010*time.Millisecond {
			t.Fatalf("rate=%d: dur=%v, want ~1s", tc.rate, dur)
		}
	}
	if _, _, err := decodeWAVToPlaybackPCM([]byte("not a wav")); err == nil {
		t.Fatal("garbage input must error")
	}
}
