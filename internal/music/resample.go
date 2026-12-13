package music

import (
	"math"
	"sync"
)

// resampler converts interleaved stereo S16 PCM between sample
// rates with a windowed-sinc (Blackman) kernel. The speaker sink
// runs at 48 kHz; Soda Music AAC is 44.1 kHz.
//
// The kernel is precomputed as a polyphase table at construction:
// one row per fractional phase. Computing sinc/window weights per
// output sample costs ~9M trig calls per second of audio, which
// measured 1.32 s of CPU per second on the speaker (A53) and
// starved the playback pipeline to ~0.75x realtime. With the
// table, process is plain multiply-add: ~6M MAC/s.
type resampler struct {
	inRate  int
	outRate int
	// table[phase] holds normalized weights for input offsets
	// -halfTaps..+halfTaps around the output center.
	table [][]float64
	// history holds recent input frames (interleaved stereo float)
	// not yet fully consumed; base is the absolute input frame
	// index of history[0]. nextOut is the absolute output frame
	// index to produce next.
	history []float64
	base    int64
	nextOut int64
	flushed bool
}

const (
	resampleHalfTaps = 32
	resamplePhases   = 1024
)

type resamplerRateKey struct {
	inRate, outRate int
}

var (
	resamplerTableMu    sync.Mutex
	resamplerTableCache = map[resamplerRateKey][][]float64{}
)

func getResamplerTable(inRate, outRate int) [][]float64 {
	key := resamplerRateKey{inRate: inRate, outRate: outRate}
	resamplerTableMu.Lock()
	if tbl, ok := resamplerTableCache[key]; ok {
		resamplerTableMu.Unlock()
		return tbl
	}
	resamplerTableMu.Unlock()

	ratio := float64(inRate) / float64(outRate)
	cutoff := 1.0
	if ratio > 1 {
		cutoff = 1 / ratio
	}
	half := float64(resampleHalfTaps)
	taps := 2*resampleHalfTaps + 1
	tbl := make([][]float64, resamplePhases)
	for phase := 0; phase < resamplePhases; phase++ {
		frac := float64(phase) / resamplePhases
		row := make([]float64, taps)
		var norm float64
		for tap := 0; tap < taps; tap++ {
			offset := float64(tap-resampleHalfTaps) - frac
			x := offset * cutoff
			w := sinc(x) * blackman(offset/half)
			row[tap] = w
			norm += w
		}
		if norm == 0 {
			norm = 1
		}
		for tap := range row {
			row[tap] /= norm
		}
		tbl[phase] = row
	}

	resamplerTableMu.Lock()
	resamplerTableCache[key] = tbl
	resamplerTableMu.Unlock()
	return tbl
}

func newResampler(inRate, outRate int) *resampler {
	r := &resampler{inRate: inRate, outRate: outRate}
	if inRate == outRate {
		return r
	}
	r.table = getResamplerTable(inRate, outRate)
	return r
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
	half := int64(resampleHalfTaps)
	availEnd := r.base + int64(len(r.history)/2)
	estOut := int(float64(frames)/ratio) + 2
	out := make([]byte, 0, estOut*4)
	for {
		center := float64(r.nextOut) * ratio
		centerIdx := int64(math.Floor(center))
		frac := center - float64(centerIdx)
		phase := int(frac*resamplePhases + 0.5)
		if phase >= resamplePhases {
			phase = 0
			centerIdx++
		}
		// Need input up to centerIdx+half (checked after phase rounding
		// so the rightmost tap is never prematurely zero-padded).
		if !r.flushed && centerIdx+half >= availEnd {
			break
		}
		if r.flushed && centerIdx-half >= availEnd {
			break
		}
		weights := r.table[phase]
		var accL, accR float64
		start := centerIdx - half
		for tap, w := range weights {
			idx := start + int64(tap)
			if idx < r.base || idx >= availEnd {
				continue // zero padding
			}
			pos := (idx - r.base) * 2
			accL += r.history[pos] * w
			accR += r.history[pos+1] * w
		}
		out = appendS16(out, accL)
		out = appendS16(out, accR)
		r.nextOut++
	}
	// Drop history the kernel can no longer reach.
	keepFrom := int64(float64(r.nextOut)*ratio) - half - 1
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

func appendS16(out []byte, v float64) []byte {
	if v > 1 {
		v = 1
	} else if v < -1 {
		v = -1
	}
	s := int16(v * 32767)
	return append(out, byte(s), byte(s>>8))
}
