package music

import (
	"encoding/binary"
	"math"
)

// spectrumAnalyzer computes 6 real-time musical frequency bands (bass -> treble)
// from 48kHz stereo S16_LE PCM chunks using Hann-windowed Goertzel filters and
// a slow global loudness reference so within-song volume dynamics (quiet intro
// vs loud chorus) and spectral pitch balance are both preserved.
type spectrumAnalyzer struct {
	smooth     [6]float64
	globalPeak float64
}

// 6 logarithmically spaced musical bands (Hz) analyzed at 8kHz mono (6x decimation).
// Sub-bass / Kick (80), Bass (200), Low-mid (480), Vocal-mid (1050), Presence (2100), Brilliance (3500).
var eqFreqs = [6]float64{80, 200, 480, 1050, 2100, 3500}

// Pink-noise perceptual tilt with vocal-formant presence (480/1050/2100 Hz)
// so gentle vocals and melody aren't drowned out by bass.
var eqTilt = [6]float64{0.78, 0.92, 1.18, 1.48, 1.75, 2.00}

func (a *spectrumAnalyzer) analyzePCM48kStereo(pcm []byte) [6]float64 {
	// 1 stereo frame = 4 bytes (L int16 + R int16). Decimate by 6 -> 8kHz mono.
	const decimate = 6
	const sampleRate = 8000.0
	const maxSamples = 128

	var samples [maxSamples]float64
	count := 0
	for off := 0; off+3 < len(pcm) && count < maxSamples; off += 4 * decimate {
		l := int16(binary.LittleEndian.Uint16(pcm[off : off+2]))
		r := int16(binary.LittleEndian.Uint16(pcm[off+2 : off+4]))
		samples[count] = (float64(l) + float64(r)) / 65536.0
		count++
	}
	if count < 16 {
		return a.smooth
	}

	// Apply a Hann window to prevent low-frequency leakage into melody bands.
	denom := float64(count - 1)
	for i := 0; i < count; i++ {
		w := 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/denom))
		samples[i] *= w
	}

	var mags [6]float64
	framePeak := 0.0
	invN := 2.0 / float64(count) // *2 compensates Hann coherent gain (0.5)
	for b, freq := range eqFreqs {
		omega := 2.0 * math.Pi * freq / sampleRate
		coeff := 2.0 * math.Cos(omega)
		var s0, s1, s2 float64
		for i := 0; i < count; i++ {
			s0 = samples[i] + coeff*s1 - s2
			s2 = s1
			s1 = s0
		}
		power := s1*s1 + s2*s2 - coeff*s1*s2
		if power < 0 {
			power = 0
		}
		mag := math.Sqrt(power) * invN * eqTilt[b]
		mags[b] = mag
		if mag > framePeak {
			framePeak = mag
		}
	}

	// Slow global loudness reference (~6-8s release): adapts to different song
	// mastering levels while preserving real intro/verse/chorus volume dynamics.
	const minRef = 0.035
	if a.globalPeak < minRef {
		a.globalPeak = minRef
	}
	if framePeak > a.globalPeak {
		a.globalPeak = a.globalPeak*0.55 + framePeak*0.45
	} else {
		a.globalPeak = a.globalPeak*0.996 + minRef*0.004
	}

	var out [6]float64
	for b := 0; b < 6; b++ {
		rel := mags[b] / a.globalPeak
		if rel < 0.04 {
			rel = 0
		} else {
			rel = (rel - 0.04) / 0.96
		}
		if rel > 1 {
			rel = 1
		}
		// Balanced perceptual curve: preserves soft vocal dynamics while
		// still giving chorus peaks strong punch.
		norm := math.Pow(rel, 1.05)
		// Tight attack for beats/notes, crisp natural decay.
		if norm > a.smooth[b] {
			a.smooth[b] = a.smooth[b]*0.15 + norm*0.85
		} else {
			a.smooth[b] = a.smooth[b]*0.62 + norm*0.38
		}
		out[b] = a.smooth[b]
	}
	return out
}
