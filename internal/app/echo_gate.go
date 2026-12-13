package app

import "time"

const (
	// echoGateHighVolRaw is the AD82584F raw Master volume threshold
	// above which the speaker enters its 221..255 nonlinear excursion
	// zone. With causal align_offset pairing and deterministic session
	// staging in xiaoya-frontend (25-34 dB ERLE), the entire 120..220
	// working range stays full-duplex so the user can barge in at any
	// time without ever being locked out by a heuristic.
	echoGateHighVolRaw = 221

	// echoGateTailDuration holds the silence gate briefly after TTS
	// playback ends when echo-gating is explicitly active.
	echoGateTailDuration = 300 * time.Millisecond
)

type echoGateInput struct {
	Mode          string // "auto" | "on" | "off"
	VolumeRaw     int    // AD82584F raw volume (120..220 normal, 221..255 overdrive)
	WakeConnected bool   // true when xiaoya-frontend IPC stats are live
	AEC           string // "engaged" | "bypass" | "off"
}

// shouldEchoGate decides whether mic frames should be replaced with
// silence while TTS is playing. Pure policy function for unit testing.
//
// In "auto" mode, the entire 120..220 range with active hardware AEC
// stays unconditionally full-duplex: the user can always interrupt
// Xiaoya (even multiple times in a row), while causal AEC prevents
// self-interruption at the acoustic layer.
func shouldEchoGate(in echoGateInput) (bool, string) {
	switch in.Mode {
	case "on":
		return true, "forced-on"
	case "off":
		return false, "forced-off"
	}
	if in.VolumeRaw >= echoGateHighVolRaw {
		return true, "high-volume"
	}
	if in.WakeConnected && in.AEC == "off" {
		return true, "aec-off"
	}
	return false, "full-duplex"
}
