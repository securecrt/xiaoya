package turen

import "math"

// This file decides whether the tap stream currently carries user
// speech, for session idle-timeout purposes: while the user is
// talking, the session must not time out; while nobody is, it must.
//
// The original rule — any single frame with RMS > 180 counts as
// activity — was calibrated for an earlier capture path and never
// re-measured after the stock tap replaced it. On-device
// measurement (2026-12-10) showed the ambient floor in a lived-in
// room at RMS 166–323 with peaks to 1145 while nobody was speaking:
// the fixed threshold sat below the noise floor, so ambient sound
// reset the 120 s idle timer forever and the session never closed.
//
// ActivityGate replaces the fixed threshold with an adaptive one:
//
//   - A noise-floor estimator tracks the ambient RMS with fast
//     attack downward and slow release upward (the classic
//     minimum-statistics shape): quiet frames pull the estimate
//     down within about a second, while sustained louder sound
//     raises it only over tens of seconds, so speech bursts and
//     the model's own AEC residual do not inflate it. The tap runs
//     in every state, so the estimate is already warm at wake.
//   - A frame counts toward activity only above
//     max(floor × margin, absolute minimum), and activity is
//     reported only after several consecutive such frames, which
//     rejects single-frame ambient peaks and clicks.
//
// With the measured floor (~200–320) the effective threshold lands
// around 800–1280: sustained ambient (≤323) never passes, speech
// (RMS in the thousands, sustained over syllables) passes easily.
// If the room genuinely gets louder for good, the floor creeps up
// and the threshold follows within seconds, so the gate
// self-corrects instead of pinning the session open.
const (
	// activityMargin is how far above the estimated floor speech
	// must sit: 4× ≈ 12 dB. The floor estimator hugs the low end
	// of the ambient distribution, so against mean ambient this is
	// effectively ~2.5–3× — clear of ambient fluctuation, far
	// below speech.
	activityMargin = 4.0
	// activityMinRMS is the absolute threshold floor (s16 scale).
	// In an ultra-quiet room the estimated floor can be tiny and
	// the ratio meaningless; 700 stays above measured ambient
	// peaks' sustained level while soft speech (~1500) still
	// passes. It also covers estimator warm-up.
	activityMinRMS = 700.0
	// activitySustainFrames is how many consecutive 40 ms frames
	// must exceed the threshold before activity is reported:
	// 5 frames = 200 ms. Ambient peaks (observed single frames to
	// 1145) and clicks die out well inside that; a spoken syllable
	// does not.
	activitySustainFrames = 5
	// floorAttackRate is the per-frame pull toward a quieter frame
	// (time constant ≈ 20 frames ≈ 0.8 s): the estimate follows
	// the room getting quieter almost immediately.
	floorAttackRate = 0.05
	// floorReleaseRate is the per-frame creep toward a louder
	// frame (time constant ≈ 2000 frames ≈ 80 s): speech bursts
	// barely move the estimate, but a sustained new ambient level
	// is adopted within seconds-to-a-minute.
	floorReleaseRate = 0.0005
)

// ActivityGate is the adaptive mic-activity detector described
// above. Feed it every tap frame's RMS via Observe; it reports
// whether the current frame sequence counts as user speech. The
// zero value is ready to use. Not safe for concurrent use; the
// caller serializes access (the controller holds its mutex).
type ActivityGate struct {
	floor   float64 // estimated ambient RMS, s16 scale
	hotRun  int     // consecutive frames above threshold
	started bool
}

// Observe feeds one 40 ms frame's RMS and reports whether it
// counts as user activity (the sustain requirement met). Floor
// estimation runs on every call regardless of the result, so the
// caller should feed frames in every session state and apply its
// own routing gates to the reported activity.
func (g *ActivityGate) Observe(rms float64) bool {
	// NaN/±Inf must not reach the floor estimator: one Inf frame
	// would pin floor at +Inf (then NaN) and blind the gate for
	// good.
	if math.IsNaN(rms) || math.IsInf(rms, 0) || rms < 0 {
		return false
	}
	if !g.started {
		g.started = true
		// Seed from the first frame, capped at the point where the
		// margin threshold takes over from the absolute minimum,
		// so a loud first frame (boot during speech) cannot blind
		// the gate while the estimate converges.
		g.floor = math.Min(rms, activityMinRMS/activityMargin)
	}

	active := false
	if rms > g.Threshold() {
		g.hotRun++
		active = g.hotRun >= activitySustainFrames
	} else {
		g.hotRun = 0
	}

	if rms < g.floor {
		g.floor += (rms - g.floor) * floorAttackRate
	} else {
		g.floor += (rms - g.floor) * floorReleaseRate
	}
	return active
}

// Floor returns the current ambient RMS estimate (0 before the
// first frame), for the admin UI's debug panel.
func (g *ActivityGate) Floor() float64 {
	return g.floor
}

// Threshold returns the RMS a frame must currently exceed to count
// toward activity: max(floor × margin, absolute minimum).
func (g *ActivityGate) Threshold() float64 {
	return math.Max(g.floor*activityMargin, activityMinRMS)
}
