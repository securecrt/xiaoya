package audio

import (
	"encoding/binary"
	"math"
)

// DCBlocker implements a first-order DC-blocking high-pass filter:
// y[n] = x[n] - x[n-1] + r * y[n-1]
type DCBlocker struct {
	r     float64
	prevX float64
	prevY float64
}

func NewDCBlocker(r float64) *DCBlocker {
	if r <= 0 || r >= 1 {
		r = 0.995
	}
	return &DCBlocker{r: r}
}

func (d *DCBlocker) Process(x float64) float64 {
	y := x - d.prevX + d.r*d.prevY
	d.prevX = x
	d.prevY = y
	return y
}

func (d *DCBlocker) Reset() {
	d.prevX = 0
	d.prevY = 0
}

// NLMS implements a Normalized Least Mean Squares adaptive echo canceller.
type NLMS struct {
	taps int
	mu   float64
	eps  float64
	w    []float64
	hist []float64
	idx  int
}

// NewNLMS creates an NLMS filter (e.g. 128 taps = 8ms at 16kHz).
func NewNLMS(taps int, mu, eps float64) *NLMS {
	if taps <= 0 {
		taps = 128
	}
	if mu <= 0 {
		mu = 0.25
	}
	if eps <= 0 {
		eps = 1e-4
	}
	return &NLMS{
		taps: taps,
		mu:   mu,
		eps:  eps,
		w:    make([]float64, taps),
		hist: make([]float64, taps),
	}
}

func (n *NLMS) Reset() {
	for i := range n.w {
		n.w[i] = 0
		n.hist[i] = 0
	}
	n.idx = 0
}

// Process takes a normalized mic sample and reference loopback sample (-1..1)
// and returns the residual echo-cancelled mic sample.
func (n *NLMS) Process(mic, ref float64) float64 {
	n.hist[n.idx] = ref

	var echoEst, norm float64
	p := n.idx
	for i := 0; i < n.taps; i++ {
		x := n.hist[p]
		echoEst += n.w[i] * x
		norm += x * x
		p--
		if p < 0 {
			p = n.taps - 1
		}
	}

	err := mic - echoEst

	// Double-talk / stability guard: skip weight update when far-end is silent
	// or residual error vastly exceeds far-end energy.
	if norm > 1e-7 {
		micPow := mic * mic
		if micPow < 4.0*norm+0.01 {
			step := n.mu * err / (norm + n.eps)
			p = n.idx
			for i := 0; i < n.taps; i++ {
				n.w[i] += step * n.hist[p]
				p--
				if p < 0 {
					p = n.taps - 1
				}
			}
		}
	}

	n.idx++
	if n.idx >= n.taps {
		n.idx = 0
	}
	return err
}

// ExtractAndDecimate48kTo16k converts raw 48kHz S32_LE 8-channel frames (multiple of 3 frames)
// into 16kHz mono float64 samples for the selected mic source ("avg4", "ch0".."ch3") and
// CH6 hardware loopback reference, plus per-channel 16-bit RMS values.
func ExtractAndDecimate48kTo16k(raw []byte, micChannel string) (mic16k []float64, ref16k []float64, chRMS [8]float64) {
	const frameBytes = 32
	totalFrames := len(raw) / frameBytes
	decimFrames := totalFrames / 3
	if decimFrames == 0 {
		return nil, nil, chRMS
	}

	mic16k = make([]float64, decimFrames)
	ref16k = make([]float64, decimFrames)
	var sumSq [8]float64

	singleCh := -1
	switch micChannel {
	case "ch0":
		singleCh = 0
	case "ch1":
		singleCh = 1
	case "ch2":
		singleCh = 2
	case "ch3":
		singleCh = 3
	}

	for outIdx := 0; outIdx < decimFrames; outIdx++ {
		var micAcc, refAcc float64
		for k := 0; k < 3; k++ {
			off := (outIdx*3 + k) * frameBytes
			var s [8]float64
			for c := 0; c < 8; c++ {
				v := int32(binary.LittleEndian.Uint32(raw[off+c*4 : off+c*4+4]))
				// Upper 16 bits of S32_LE represent standard 16-bit PCM scale.
				v16 := float64(v) / 65536.0
				s[c] = v16
				sumSq[c] += v16 * v16
			}
			if singleCh >= 0 {
				micAcc += s[singleCh]
			} else {
				micAcc += (s[0] + s[1] + s[2] + s[3]) * 0.25
			}
			refAcc += s[6]
		}
		mic16k[outIdx] = micAcc / 3.0
		ref16k[outIdx] = refAcc / 3.0
	}

	usedFrames := float64(decimFrames * 3)
	for c := 0; c < 8; c++ {
		chRMS[c] = math.Sqrt(sumSq[c] / usedFrames)
	}
	return mic16k, ref16k, chRMS
}

func clampInt16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}
