package music

import "testing"

// BenchmarkResample441To48 guards the playback pipeline budget:
// resampling must stay far under realtime on the speaker CPU.
// The direct-convolution version measured 1.32 s per second of
// audio on-device and starved playback to ~0.75x realtime.
func BenchmarkResample441To48(b *testing.B) {
	in := make([]byte, 44100*4)
	for i := range in {
		in[i] = byte(i)
	}
	r := newResampler(44100, 48000)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		r.history = r.history[:0]
		r.base, r.nextOut, r.flushed = 0, 0, false
		// Feed in pipeline-sized chunks like pumpPCM does.
		for off := 0; off < len(in); off += 16384 {
			end := off + 16384
			if end > len(in) {
				end = len(in)
			}
			_ = r.process(in[off:end], end == len(in))
		}
	}
}
