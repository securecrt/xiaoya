package app

import "math"

// This file decides whether the wake-daemon mic stream currently
// carries user speech, for session idle-timeout purposes: while
// the user is talking, the session must not time out; while
// nobody is, it must.
//
// Level scale (audio-frontend step 3, 2026-12-11): the daemon
// no longer runs a continuous AGC. At wake success it sets a
// one-shot gain from the wake-phrase history peak
// (gain = clamp(13107.2/peak, 1/300, 300), phrase peak lands
// at 0.4 FS) and freezes it until the next wake. The IPC audio
// scale is therefore fixed for the whole session and
// distance-independent: normalised speech frame RMS sits
// around 3000 (s16) whether the talker woke it from 1 m or
// 5 m, and quiet-room ambient around 700-1200 (offline far3m
// through the current chain: speech 40 ms RMS p10/median
// 2381/3110, ambient max 1898). The idle threshold is a fixed
// constant on that scale — no adaptive floor in the decision,
// so the scale cannot drift or be wound up by the room.
//
// History: the original fixed threshold (RMS > 180) sat below
// the then-current capture path's ambient floor (166-323) and
// pinned sessions open; the adaptive-floor gate that replaced
// it was calibrated for the continuous-AGC scale, where the
// gain itself moved. On the normalised scale its
// max(floor*4, 1400) threshold landed near 2900 against
// far-field speech and barely recognised the talker at all
// (offline simulation: 4 active frames inside 9 wake phrases),
// while still letting ambient frames through. The floor
// estimator below is kept for debug observability only.
//
// Known limitation, unchanged in kind: if the room is loud at
// wake time (TV/music near wake-phrase level), ambient RMS on
// the normalised scale can exceed the fixed threshold and hold
// the session open. No level-only gate separates that from
// speech; the transcript/model activity sources still bound
// the common cases.
const (
	// activityThresholdRMS is the fixed RMS (s16 scale, 40 ms
	// frames) a frame must exceed to count toward mic
	// activity, on the daemon's wake-normalised scale:
	// above quiet-room ambient (max ~1900 measured offline),
	// below normalised speech (p10 ~2380).
	activityThresholdRMS = 2000.0
	// activitySustainFrames is how many consecutive 40 ms
	// frames must exceed the threshold before activity is
	// reported: 10 frames = 400 ms. Ambient peaks and clicks
	// die out well inside that; a spoken syllable does not.
	activitySustainFrames = 10
	// floorAttackRate / floorReleaseRate drive the debug-only
	// ambient estimate (fast down, slow up).
	floorAttackRate  = 0.05
	floorReleaseRate = 0.002
)

// activityGate is the fixed-scale mic-activity detector
// described above. Feed it every mic frame's RMS via observe;
// it reports whether the current frame sequence counts as user
// speech. The zero value is ready to use. Not safe for
// concurrent use; the caller serializes access (the controller
// holds its mutex).
type activityGate struct {
	floor   float64 // debug-only ambient RMS estimate, s16 scale
	hotRun  int     // consecutive frames above threshold
	started bool
}

// Observe feeds one 40 ms frame's RMS and reports whether it
// counts as user activity (the sustain requirement met).
func (g *activityGate) observe(rms float64) bool {
	// NaN/±Inf must not reach the floor estimator or the
	// sustain counter.
	if math.IsNaN(rms) || math.IsInf(rms, 0) || rms < 0 {
		return false
	}
	if !g.started {
		g.started = true
		g.floor = rms
	}

	active := false
	if rms > activityThresholdRMS {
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

// floorRMS returns the debug-only ambient RMS estimate (0
// before the first frame), for the admin UI's debug panel.
func (g *activityGate) floorRMS() float64 {
	return g.floor
}

// threshold returns the fixed RMS a frame must exceed to count
// toward mic activity, on the wake-normalised scale.
func (g *activityGate) threshold() float64 {
	return activityThresholdRMS
}
