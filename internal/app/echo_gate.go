package app

import "time"

const (
	// echoGateHighVolRaw is the AD82584F raw Master volume threshold
	// above which the speaker enters its 221..255 nonlinear excursion
	// zone. With causal align_offset AEC pairing in xiaoya-frontend
	// (~17+ dB ERLE), the entire 120..220 working range stays
	// full-duplex so the user can barge in directly at any time.
	echoGateHighVolRaw = 221

	// echoGateTailDuration holds the silence gate briefly after TTS
	// playback ends when echo-gating is active.
	echoGateTailDuration = 300 * time.Millisecond

	// echoInterruptWindow is the rolling window in which repeated
	// Gemini interrupted events during/right after TTS playback latch
	// half-duplex echo gating to stop a self-interruption loop.
	echoInterruptWindow = 10 * time.Second

	// echoInterruptLatchDuration is how long an auto-latched echo gate
	// stays active before automatically returning to full-duplex.
	echoInterruptLatchDuration = 20 * time.Second
)

type echoGateInput struct {
	Mode          string  // "auto" | "on" | "off"
	VolumeRaw     int     // AD82584F raw volume (120..220 normal, 221..255 overdrive)
	WakeConnected bool    // true when xiaoya-frontend IPC stats are live
	AEC           string  // "engaged" | "bypass" | "off"
	ErleWinDB     float64 // 1s window ERLE from xiaoya-frontend
	ErleCumDB     float64 // cumulative ERLE from xiaoya-frontend
	Latched       bool    // circuit-breaker latched by repeated self-interrupts
}

// shouldEchoGate decides whether mic frames should be replaced with
// silence while TTS is playing. Pure policy function for unit testing.
func shouldEchoGate(in echoGateInput) (bool, string) {
	switch in.Mode {
	case "on":
		return true, "forced-on"
	case "off":
		return false, "forced-off"
	}
	if in.Latched {
		return true, "interrupt-latch"
	}
	if in.VolumeRaw >= echoGateHighVolRaw {
		return true, "high-volume"
	}
	if in.WakeConnected && in.AEC == "off" {
		return true, "aec-off"
	}
	return false, "full-duplex"
}

// echoInterruptTracker temporarily latches half-duplex gating if
// Gemini fires >=2 interrupts during/immediately after TTS within
// echoInterruptWindow, preventing self-interruption loops while
// automatically recovering after echoInterruptLatchDuration.
type echoInterruptTracker struct {
	count        int
	firstAt      time.Time
	latchedUntil time.Time
}

func (t *echoInterruptTracker) reset() {
	t.count = 0
	t.firstAt = time.Time{}
	t.latchedUntil = time.Time{}
}

func (t *echoInterruptTracker) isLatched(now time.Time) bool {
	return !t.latchedUntil.IsZero() && now.Before(t.latchedUntil)
}

// record returns true on the transition that latches the gate.
func (t *echoInterruptTracker) record(now time.Time) bool {
	if t.isLatched(now) {
		t.latchedUntil = now.Add(echoInterruptLatchDuration)
		return false
	}
	if t.count == 0 || now.Sub(t.firstAt) > echoInterruptWindow {
		t.count = 1
		t.firstAt = now
		return false
	}
	t.count++
	if t.count >= 2 {
		t.count = 0
		t.firstAt = time.Time{}
		t.latchedUntil = now.Add(echoInterruptLatchDuration)
		return true
	}
	return false
}
