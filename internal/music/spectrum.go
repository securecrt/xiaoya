package music

import (
	"encoding/binary"
	"math"
)

// spectrumAnalyzer computes 6 real-time frequency bands (bass -> treble) from
// 48kHz stereo S16_LE PCM chunks using lightweight Goertzel filters + adaptive
// peak tracking.
type spectrumAnalyzer struct {
	smooth [6]float64
	peak   [6]float64
}

// 6 target frequencies (Hz) analyzed at 8kHz decimated mono (6x decimation from 48kHz).
var eqFreqs = [6]float64{90, 220, 520, 1100, 2200, 3400}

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

	var out [6]float64
	invN := 1.0 / float64(count)
	for b, freq := range eqFreqs {
		omega := 2.0 * math.Pi * freq / sampleRate
		coeff := 2.0 * math.Cos(omega)
		var s0, s1, s2 float64
		for i := 0; i < count; i++ {
			// Simple Hann-like windowing isn't needed for LED visuals; raw Goertzel is crisp and fast.
			s0 = samples[i] + coeff*s1 - s2
			s2 = s1
			s1 = s0
		}
		power := s1*s1 + s2*s2 - coeff*s1*s2
		if power < 0 {
			power = 0
		}
		mag := math.Sqrt(power) * invN

		// Adaptive per-band peak tracker so quiet and loud songs both dance vividly.
		if a.peak[b] < 0.015 {
			a.peak[b] = 0.015
		}
		if mag > a.peak[b] {
			a.peak[b] = mag
		} else {
			a.peak[b] = a.peak[b]*0.985 + 0.015*0.015
		}

		norm := mag / a.peak[b]
		if norm > 1 {
			norm = 1
		}
		// Fast attack, smooth decay.
		if norm > a.smooth[b] {
			a.smooth[b] = a.smooth[b]*0.30 + norm*0.70
		} else {
			a.smooth[b] = a.smooth[b]*0.72 + norm*0.28
		}
		out[b] = a.smooth[b]
	}
	return out
}
