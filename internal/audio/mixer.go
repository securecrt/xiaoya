// Package audio manages ALSA mixer volume, 8-channel PDM capture, echo processing, and PulseAudio playback.
package audio

import (
	"strconv"
	"sync/atomic"

	"xiaoya-ai/internal/executil"
)

// mixerControl is the amixer control name, set once at startup
// from config (stock "Master", mainline "AD82584F Master"). It is
// atomic because SetMixerControl (startup) and SetMasterVolume
// (controller/task goroutines) are not serialized with each other.
var mixerControl atomic.Pointer[string]

const defaultMixerControl = "AD82584F Master"

// SetMixerControl overrides the amixer control name. Empty keeps
// the current value.
func SetMixerControl(name string) {
	if name != "" {
		mixerControl.Store(&name)
	}
}

func mixerControlName() string {
	if p := mixerControl.Load(); p != nil {
		return *p
	}
	return defaultMixerControl
}

// SetMasterVolume sets the hardware Master mixer volume clamped to 0..255.
func SetMasterVolume(vol int) (int, error) {
	vol = clampInt(vol, 0, 255)
	if err := executil.Command("amixer", "-c", "0", "set", mixerControlName(), strconv.Itoa(vol)).Run(); err != nil {
		return vol, err
	}
	return vol, nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
