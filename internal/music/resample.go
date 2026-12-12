package music

import "math"

// resampler converts interleaved stereo S16 PCM between sample
// rates with a windowed-sinc (Blackman) kernel. The speaker sink
// runs at 48 kHz; Soda Music AAC is 44.1 kHz. Linear interpolation
// would alias audibly, a full polyphase bank is overkill for one
// fixed ratio: direct convolution at 48k*2ch with a 64-tap kernel
// is ~6M multiply-adds per second, negligible on the speaker CPU.
type resampler struct {
	inRate  int
	outRate int
	// history holds recent input frames (interleaved stereo float)
	// not yet fully consumed; base is the absolute input frame
	// index of history[0]. nextOut is the absolute output frame
	// index to produce next.
	history []float64
	base    int64
	nextOut int64
	flushed bool
}

const resampleHalfTaps = 32

func newResampler(inRate, outRate int) *resampler {
	return &resampler{inRate: inRate, outRate: outRate}
}

// process feeds input PCM and returns output PCM ready to write.
// With flush=true the tail is emitted with zero padding past EOF.
func (r *resampler) process(in []byte, flush bool) []byte {
	if r.inRate == r.outRate {
		out := make([]byte, len(in))
		copy(out, in)
		return out
	}
	frames := len(in) / 4
	for i := 0; i < frames; i++ {
		l := int16(uint16(in[i*4]) | uint16(in[i*4+1])<<8)
		rr := int16(uint16(in[i*4+2]) | uint16(in[i*4+3])<<8)
		r.history = append(r.history, float64(l)/32768, float64(rr)/32768)
	}
	if flush {
		r.flushed = true
	}
	ratio := float64(r.inRate) / float64(r.outRate)
	// Cutoff scaled for downsampling so the kernel anti-aliases.
	cutoff := 1.0
	if ratio > 1 {
		cutoff = 1 / ratio
	}
	half := float64(resampleHalfTaps)
	availEnd := r.base + int64(len(r.history)/2) // one past last input frame
	var out []byte
	for {
		center := float64(r.nextOut) * ratio
		// Need input up to center+half/cutoff; wait for more unless
		// flushing (zero-pad past the end).
		if !r.flushed && center+half/cutoff >= float64(availEnd) {
			break
		}
		if r.flushed && center-half/cutoff >= float64(availEnd) {
			break
		}
		var accL, accR, norm float64
		start := int64(math.Ceil(center - half/cutoff))
		end := int64(math.Floor(center + half/cutoff))
		for idx := start; idx <= end; idx++ {
			x := (float64(idx) - center) * cutoff
			w := sinc(x) * blackman(x/half)
			norm += w
			if idx < r.base || idx >= availEnd {
				continue // zero padding
			}
			pos := (idx - r.base) * 2
			accL += r.history[pos] * w
			accR += r.history[pos+1] * w
		}
		if norm == 0 {
			norm = 1
		}
		out = append(out, clampS16(accL/norm)...)
		out = append(out, clampS16(accR/norm)...)
		r.nextOut++
	}
	// Drop history the kernel can no longer reach.
	keepFrom := int64(float64(r.nextOut)*ratio - half/cutoff - 1)
	if keepFrom > r.base {
		drop := keepFrom - r.base
		if drop > int64(len(r.history)/2) {
			drop = int64(len(r.history) / 2)
		}
		r.history = append(r.history[:0], r.history[drop*2:]...)
		r.base += drop
	}
	return out
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

func blackman(x float64) float64 {
	if x <= -1 || x >= 1 {
		return 0
	}
	return 0.42 + 0.5*math.Cos(math.Pi*x) + 0.08*math.Cos(2*math.Pi*x)
}

func clampS16(v float64) []byte {
	if v > 1 {
		v = 1
	} else if v < -1 {
		v = -1
	}
	s := int16(v * 32767)
	return []byte{byte(s), byte(s >> 8)}
}
