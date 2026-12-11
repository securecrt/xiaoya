package audio

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"xiaoya-ai/internal/executil"
)

// Playback sink abstraction: the same raw S16_LE PCM stream can go to
// PulseAudio (pacat, stock firmware) or straight to ALSA (aplay,
// mainline rootfs, which has no PulseAudio). Selection order:
//
//  1. XIAOYA_PLAYBACK_SINK=pacat|aplay forces a backend.
//  2. Otherwise auto-detect: pacat present in PATH wins (stock
//     behaviour unchanged), else aplay.
//
// The ALSA device defaults to hw:0,2 (AD82584F playback on the
// mainline kernel) and can be overridden with XIAOYA_ALSA_DEVICE.
// hw:0,2 natively takes only 48kHz stereo (verified on-device:
// 24kHz mono is rejected, "Channels count non available"), so
// non-native specs transparently use the plughw: twin of the
// device and let ALSA convert rate/channels.
type SinkKind string

const (
	SinkPacat SinkKind = "pacat"
	SinkAplay SinkKind = "aplay"
)

// SinkSpec describes one raw PCM stream fed to a sink process stdin.
type SinkSpec struct {
	Rate      int // sample rate, Hz
	Channels  int
	LatencyMs int // pacat --latency-msec / aplay --buffer-time
	ProcessMs int // pacat --process-time-msec; 0 omits the flag
}

const defaultALSADevice = "hw:0,2"

func ResolveSink() SinkKind {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("XIAOYA_PLAYBACK_SINK"))) {
	case string(SinkAplay):
		return SinkAplay
	case string(SinkPacat):
		return SinkPacat
	}
	if executil.Resolve("pacat") != "pacat" {
		return SinkPacat
	}
	if executil.Resolve("aplay") != "aplay" {
		return SinkAplay
	}
	return SinkPacat
}

func ALSADevice() string {
	if d := strings.TrimSpace(os.Getenv("XIAOYA_ALSA_DEVICE")); d != "" {
		return d
	}
	return defaultALSADevice
}

// sinkArgs is the pure argument builder, split out for tests.
func sinkArgs(kind SinkKind, spec SinkSpec, device string) (string, []string) {
	if kind == SinkAplay {
		if (spec.Rate != 48000 || spec.Channels != 2) && strings.HasPrefix(device, "hw:") {
			device = "plug" + device
		}
		return "aplay", []string{
			"-q",
			"-D", device,
			"-f", "S16_LE",
			"-r", strconv.Itoa(spec.Rate),
			"-c", strconv.Itoa(spec.Channels),
			"-t", "raw",
			"--buffer-time=" + strconv.Itoa(spec.LatencyMs*1000),
		}
	}
	args := []string{
		"--playback",
		"--format=s16le",
		"--rate=" + strconv.Itoa(spec.Rate),
		"--channels=" + strconv.Itoa(spec.Channels),
		"--latency-msec=" + strconv.Itoa(spec.LatencyMs),
	}
	if spec.ProcessMs > 0 {
		args = append(args, "--process-time-msec="+strconv.Itoa(spec.ProcessMs))
	}
	return "pacat", args
}

// SinkCommand builds the sink process for spec; PCM is written to its
// stdin. ctx cancellation kills the process (barge-in / stream stop).
func SinkCommand(ctx context.Context, spec SinkSpec) *exec.Cmd {
	name, args := sinkArgs(ResolveSink(), spec, ALSADevice())
	return executil.CommandContext(ctx, name, args...)
}
