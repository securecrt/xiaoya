package app

import (
	"math"
	"testing"
)

// feed pushes n frames at the given RMS through the gate and
// returns how many of them reported activity.
func feed(g *activityGate, rms float64, n int) int {
	bumps := 0
	for i := 0; i < n; i++ {
		if g.observe(rms) {
			bumps++
		}
	}
	return bumps
}

// Levels are on the daemon's wake-normalised scale (step 3):
// speech frame RMS ~3000, quiet-room ambient ~700-1200,
// threshold fixed at activityThresholdRMS.

// Quiet-room ambient on the normalised scale must never count
// as activity, however long it lasts — the session idle timer
// depends on it.
func TestActivityGateConstantAmbient(t *testing.T) {
	var g activityGate
	if bumps := feed(&g, 1000, 7500); bumps != 0 { // 5 minutes
		t.Fatalf("constant ambient 1000 produced %d activity bumps, want 0", bumps)
	}
	if g.threshold() != activityThresholdRMS {
		t.Fatalf("threshold = %.0f, want fixed %.0f", g.threshold(), activityThresholdRMS)
	}
}

func TestActivityGateSpeechOverAmbient(t *testing.T) {
	var g activityGate
	feed(&g, 1000, 250)
	// Speech must satisfy the sustain requirement first: no bump
	// inside the first activitySustainFrames-1 loud frames.
	if bumps := feed(&g, 3100, activitySustainFrames-1); bumps != 0 {
		t.Fatalf("speech bumped %d times before sustain met, want 0", bumps)
	}
	// Sustained normalised speech bumps.
	if bumps := feed(&g, 3100, 75); bumps == 0 {
		t.Fatal("sustained speech at RMS 3100 over ambient 1000 produced no bumps")
	}
	// Back to ambient: bumps stop immediately.
	if bumps := feed(&g, 1000, 250); bumps != 0 {
		t.Fatalf("ambient after speech produced %d bumps, want 0", bumps)
	}
}

// Single-frame peaks and short clicks must not count, even
// well above the threshold.
func TestActivityGateSpikesRejected(t *testing.T) {
	var g activityGate
	feed(&g, 1000, 250)
	if bumps := feed(&g, 6000, 1); bumps != 0 {
		t.Fatalf("single-frame spike produced %d bumps, want 0", bumps)
	}
	feed(&g, 1000, 25)
	if bumps := feed(&g, 6000, activitySustainFrames-1); bumps != 0 {
		t.Fatalf("%d-frame spike produced %d bumps, want 0", activitySustainFrames-1, bumps)
	}
}

// The threshold is fixed: ambient level changes do not move
// it, and below-threshold ambient never bumps no matter how
// the debug floor estimate drifts.
func TestActivityGateThresholdFixed(t *testing.T) {
	var g activityGate
	feed(&g, 300, 250)
	if bumps := feed(&g, 1800, 7500); bumps != 0 {
		t.Fatalf("ambient 1800 produced %d bumps, want 0", bumps)
	}
	if g.threshold() != activityThresholdRMS {
		t.Fatalf("threshold moved to %.0f, want fixed %.0f", g.threshold(), activityThresholdRMS)
	}
	if bumps := feed(&g, 3100, 75); bumps == 0 {
		t.Fatal("speech after ambient step produced no bumps")
	}
}

// Boot straight into ambient: warm-up must not produce false
// activity either.
func TestActivityGateWarmUpAtAmbient(t *testing.T) {
	var g activityGate
	if bumps := feed(&g, 1200, 3000); bumps != 0 {
		t.Fatalf("warm-up at ambient 1200 produced %d bumps, want 0", bumps)
	}
}

// One +Inf RMS frame must not poison the gate.
func TestActivityGateInfFrameIgnored(t *testing.T) {
	var g activityGate
	feed(&g, 1000, 250)
	before := g.floorRMS()
	if g.observe(math.Inf(1)) {
		t.Fatal("+Inf frame reported activity")
	}
	if g.observe(math.NaN()) {
		t.Fatal("NaN frame reported activity")
	}
	if floor := g.floorRMS(); floor != before {
		t.Fatalf("floor = %v after Inf/NaN frames, want unchanged %v", floor, before)
	}
	if bumps := feed(&g, 3100, 75); bumps == 0 {
		t.Fatal("speech no longer detected after Inf/NaN frames")
	}
}
