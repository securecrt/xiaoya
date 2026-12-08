// Package audio manages ALSA mixer volume, 8-channel PDM capture, echo processing, and PulseAudio playback.
package audio

import (
	"fmt"
	"regexp"
	"strconv"

	"xiaoya-ai/internal/executil"
)

var monoVolRe = regexp.MustCompile(`Mono:\s*(\d+)`)

// GetMasterVolume reads the current hardware Master mixer volume (0..255).
func GetMasterVolume() (int, error) {
	out, err := executil.Command("amixer", "get", "Master").Output()
	if err != nil {
		return 0, err
	}
	m := monoVolRe.FindSubmatch(out)
	if len(m) < 2 {
		return 0, fmt.Errorf("unexpected amixer output")
	}
	v, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0, err
	}
	return clampInt(v, 0, 255), nil
}

// SetMasterVolume sets the hardware Master mixer volume clamped to 0..255.
func SetMasterVolume(vol int) (int, error) {
	vol = clampInt(vol, 0, 255)
	if err := executil.Command("amixer", "set", "Master", strconv.Itoa(vol)).Run(); err != nil {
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
