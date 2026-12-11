package turen

import (
	"math"
	"testing"
)

// feed pushes n frames at the given RMS through the gate and
// returns how many of them reported activity.
func feed(g *ActivityGate, rms float64, n int) int {
	bumps := 0
	for i := 0; i < n; i++ {
		if g.Observe(rms) {
			bumps++
		}
	}
	return bumps
}

// settle runs the gate at a constant ambient level long enough for
// the floor estimate to converge there.
func settle(g *ActivityGate, ambient float64) {
	feed(g, ambient, 250) // 10 s of frames
}

// The reported bug: ambient RMS 300 (measured 166–323 at home)
// must never count as activity, however long it lasts. The old
// fixed threshold of 180 fired on every frame.
func TestActivityGateConstantAmbient(t *testing.T) {
	var g ActivityGate
	if bumps := feed(&g, 300, 7500); bumps != 0 { // 5 minutes
		t.Fatalf("constant ambient 300 produced %d activity bumps, want 0", bumps)
	}
	if g.Floor() < 290 || g.Floor() > 310 {
		t.Fatalf("floor = %.0f, want ≈300", g.Floor())
	}
	if g.Threshold() < 1100 || g.Threshold() > 1300 {
		t.Fatalf("threshold = %.0f, want ≈1200 (floor × margin)", g.Threshold())
	}
}

func TestActivityGateSpeechOverAmbient(t *testing.T) {
	var g ActivityGate
	settle(&g, 300)

	// Speech must satisfy the sustain requirement first: no bump
	// inside the first activitySustainFrames-1 loud frames.
	if bumps := feed(&g, 5000, activitySustainFrames-1); bumps != 0 {
		t.Fatalf("speech bumped %d times before sustain met, want 0", bumps)
	}
	// Sustained speech (3 s total) bumps.
	if bumps := feed(&g, 5000, 75); bumps == 0 {
		t.Fatal("sustained speech at RMS 5000 over ambient 300 produced no bumps")
	}
	// Back to ambient: bumps stop immediately.
	if bumps := feed(&g, 300, 250); bumps != 0 {
		t.Fatalf("ambient after speech produced %d bumps, want 0", bumps)
	}
}

// Single-frame ambient peaks (observed to 1145) and short clicks
// must not count, even well above the threshold.
func TestActivityGateSpikesRejected(t *testing.T) {
	var g ActivityGate
	settle(&g, 300)
	if bumps := feed(&g, 5000, 1); bumps != 0 {
		t.Fatalf("single-frame spike produced %d bumps, want 0", bumps)
	}
	feed(&g, 300, 25)
	if bumps := feed(&g, 5000, activitySustainFrames-1); bumps != 0 {
		t.Fatalf("%d-frame spike produced %d bumps, want 0", activitySustainFrames-1, bumps)
	}
}

// The room gets louder for good (ambient 150 → 400): the floor
// adapts upward and the new ambient never counts as activity.
func TestActivityGateAmbientStep(t *testing.T) {
	var g ActivityGate
	settle(&g, 150)
	if bumps := feed(&g, 400, 7500); bumps != 0 { // 5 minutes
		t.Fatalf("ambient step to 400 produced %d bumps, want 0", bumps)
	}
	if g.Floor() < 350 {
		t.Fatalf("floor = %.0f after step, want adapted toward 400", g.Floor())
	}
}

// A sustained ambient level above the current threshold (someone
// turns a TV on: 150 → 900) may bump briefly, but the floor must
// creep up and shut the gate again — never pin it open.
func TestActivityGateLoudAmbientStepSelfCorrects(t *testing.T) {
	var g ActivityGate
	settle(&g, 150)
	feed(&g, 900, 500)                            // 20 s for the floor to adopt the new ambient
	if bumps := feed(&g, 900, 1500); bumps != 0 { // following minute
		t.Fatalf("sustained loud ambient still produced %d bumps after adaptation, want 0", bumps)
	}
	// And speech still gets through afterwards.
	if bumps := feed(&g, 5000, 75); bumps == 0 {
		t.Fatal("speech after loud-ambient adaptation produced no bumps")
	}
}

// Ultra-quiet room: the absolute minimum threshold must not block
// soft speech.
func TestActivityGateQuietRoomSoftSpeech(t *testing.T) {
	var g ActivityGate
	settle(&g, 60)
	if g.Threshold() != activityMinRMS {
		t.Fatalf("threshold = %.0f in quiet room, want absolute minimum %.0f", g.Threshold(), activityMinRMS)
	}
	if bumps := feed(&g, 1500, 50); bumps == 0 {
		t.Fatal("soft speech at RMS 1500 over floor 60 produced no bumps")
	}
}

// Boot straight into the measured home ambient: warm-up must not
// produce false activity either.
func TestActivityGateWarmUpAtHomeAmbient(t *testing.T) {
	var g ActivityGate
	if bumps := feed(&g, 323, 3000); bumps != 0 { // 2 minutes from cold
		t.Fatalf("warm-up at ambient 323 produced %d bumps, want 0", bumps)
	}
}

// One +Inf RMS frame must not poison the floor estimator (floor
// would pin at +Inf, then NaN, blinding the gate for good).
func TestActivityGateInfFrameIgnored(t *testing.T) {
	var g ActivityGate
	settle(&g, 300)
	before := g.Floor()
	if g.Observe(math.Inf(1)) {
		t.Fatal("+Inf frame reported activity")
	}
	if g.Observe(math.NaN()) {
		t.Fatal("NaN frame reported activity")
	}
	if floor := g.Floor(); floor != before {
		t.Fatalf("floor = %v after Inf/NaN frames, want unchanged %v", floor, before)
	}
	if bumps := feed(&g, 5000, 75); bumps == 0 {
		t.Fatal("speech no longer detected after Inf/NaN frames")
	}
}
