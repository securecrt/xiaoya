package app

import "time"

const (
	// echoGateHighVolRaw is the AD82584F raw Master volume threshold
	// (~60% on the 120..220 scale) above which speaker excursion
	// enters nonlinear distortion and linear Speex AEC loses ERLE.
	echoGateHighVolRaw = 180

	// echoGateMinERLEDB is the minimum window/cumulative AEC ERLE (dB)
	// required to trust full-duplex barge-in without self-interruption.
	echoGateMinERLEDB = 8.0

	// echoGateTailDuration holds the silence gate briefly after TTS
	// playback ends so room reverberation does not bounce back into
	// Gemini's VAD.
	echoGateTailDuration = 300 * time.Millisecond

	// echoInterruptWindow is the rolling window in which repeated
	// Gemini interrupted events during/right after TTS playback latch
	// half-duplex echo gating for the remainder of the session.
	echoInterruptWindow = 15 * time.Second
)

type echoGateInput struct {
	Mode          string  // "auto" | "on" | "off"
	VolumeRaw     int     // AD82584F raw volume (120..220)
	WakeConnected bool    // true when xiaoya-frontend IPC stats are live
	AEC           string  // "engaged" | "bypass" | "off"
	ErleWinDB     float64 // 1s window ERLE from xiaoya-frontend
	ErleCumDB     float64 // cumulative ERLE from xiaoya-frontend
	Latched       bool    // session circuit-breaker latched by repeated interrupts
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
	// Default: "auto" (commercial-style adaptive gating).
	if in.Latched {
		return true, "interrupt-latch"
	}
	if in.VolumeRaw >= echoGateHighVolRaw {
		return true, "high-volume"
	}
	if in.WakeConnected {
		if in.AEC == "off" {
			return true, "aec-off"
		}
		if in.AEC == "engaged" {
			if in.ErleWinDB != 0 && in.ErleWinDB < echoGateMinERLEDB {
				return true, "low-erle-win"
			}
			if in.ErleWinDB == 0 && in.ErleCumDB > 0 && in.ErleCumDB < echoGateMinERLEDB {
				return true, "low-erle-cum"
			}
		}
	}
	return false, "full-duplex"
}

// echoInterruptTracker latches half-duplex gating for the current
// session if Gemini fires >=2 interrupts during/immediately after TTS
// within echoInterruptWindow.
type echoInterruptTracker struct {
	count   int
	firstAt time.Time
	latched bool
}

func (t *echoInterruptTracker) reset() {
	t.count = 0
	t.firstAt = time.Time{}
	t.latched = false
}

// record returns true on the transition that latches the gate.
func (t *echoInterruptTracker) record(now time.Time) bool {
	if t.latched {
		return false
	}
	if t.count == 0 || now.Sub(t.firstAt) > echoInterruptWindow {
		t.count = 1
		t.firstAt = now
		return false
	}
	t.count++
	if t.count >= 2 {
		t.latched = true
		return true
	}
	return false
}
