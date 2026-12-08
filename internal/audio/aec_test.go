package audio

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestDCBlockerRemovesOffset(t *testing.T) {
	dc := NewDCBlocker(0.995)
	var last float64
	for i := 0; i < 4000; i++ {
		last = dc.Process(500.0)
	}
	if math.Abs(last) > 1.0 {
		t.Fatalf("expected DC offset to settle near 0, got %v", last)
	}
}

func TestNLMSReducesEcho(t *testing.T) {
	aec := NewNLMS(64, 0.3, 1e-4)
	var preErrSq, postErrSq float64
	refHist := make([]float64, 4000)
	for i := 0; i < 4000; i++ {
		ref := 0.3*math.Sin(2*math.Pi*440*float64(i)/16000) + 0.2*math.Cos(2*math.Pi*910*float64(i)/16000)
		refHist[i] = ref
		delayed := 0.0
		if i >= 11 {
			delayed = 0.6*refHist[i-10] - 0.2*refHist[i-11]
		}
		out := aec.Process(delayed, ref)
		if i < 500 {
			preErrSq += delayed * delayed
		} else if i >= 3000 {
			postErrSq += out * out
		}
	}
	if postErrSq > preErrSq*0.1 {
		t.Fatalf("NLMS did not suppress echo sufficiently: pre=%v post=%v", preErrSq, postErrSq)
	}
}

func TestExtractAndDecimate48kTo16k(t *testing.T) {
	// 6 frames at 48kHz -> 2 frames at 16kHz
	raw := make([]byte, 6*32)
	for f := 0; f < 6; f++ {
		// CH0..CH3 = 100 << 16, CH4..CH5 = garbage, CH6 = 200 << 16, CH7 = 200 << 16
		for c := 0; c < 4; c++ {
			binary.LittleEndian.PutUint32(raw[f*32+c*4:], uint32(int32(100<<16)))
		}
		dead := int32(-9999) << 16
		binary.LittleEndian.PutUint32(raw[f*32+4*4:], uint32(dead))
		binary.LittleEndian.PutUint32(raw[f*32+5*4:], uint32(dead))
		binary.LittleEndian.PutUint32(raw[f*32+6*4:], uint32(int32(200<<16)))
		binary.LittleEndian.PutUint32(raw[f*32+7*4:], uint32(int32(200<<16)))
	}

	mic, ref, rms := ExtractAndDecimate48kTo16k(raw, "avg4")
	if len(mic) != 2 || len(ref) != 2 {
		t.Fatalf("expected 2 decimated frames, got mic=%d ref=%d", len(mic), len(ref))
	}
	if math.Abs(mic[0]-100) > 0.01 || math.Abs(ref[0]-200) > 0.01 {
		t.Fatalf("unexpected decimated values: mic=%v ref=%v", mic[0], ref[0])
	}
	if math.Abs(rms[0]-100) > 0.01 || math.Abs(rms[6]-200) > 0.01 {
		t.Fatalf("unexpected channel RMS: %v", rms)
	}
}
