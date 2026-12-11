package audio

import (
	"reflect"
	"testing"
)

func TestSinkArgsAplayMusic(t *testing.T) {
	name, args := sinkArgs(SinkAplay, SinkSpec{Rate: 48000, Channels: 2, LatencyMs: 120}, "hw:0,2")
	if name != "aplay" {
		t.Fatalf("name = %q", name)
	}
	want := []string{"-q", "-D", "hw:0,2", "-f", "S16_LE", "-r", "48000", "-c", "2", "-t", "raw", "--buffer-time=120000"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
}

func TestSinkArgsPacatTTS(t *testing.T) {
	name, args := sinkArgs(SinkPacat, SinkSpec{Rate: 24000, Channels: 1, LatencyMs: 40, ProcessMs: 20}, "hw:0,2")
	if name != "pacat" {
		t.Fatalf("name = %q", name)
	}
	want := []string{"--playback", "--format=s16le", "--rate=24000", "--channels=1", "--latency-msec=40", "--process-time-msec=20"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
}

func TestResolveSinkEnvOverride(t *testing.T) {
	t.Setenv("XIAOYA_PLAYBACK_SINK", "aplay")
	if got := ResolveSink(); got != SinkAplay {
		t.Fatalf("ResolveSink = %q, want aplay", got)
	}
	t.Setenv("XIAOYA_PLAYBACK_SINK", "pacat")
	if got := ResolveSink(); got != SinkPacat {
		t.Fatalf("ResolveSink = %q, want pacat", got)
	}
}

func TestSinkArgsAplayTTSUsesPlughw(t *testing.T) {
	_, args := sinkArgs(SinkAplay, SinkSpec{Rate: 24000, Channels: 1, LatencyMs: 40, ProcessMs: 20}, "hw:0,2")
	want := []string{"-q", "-D", "plughw:0,2", "-f", "S16_LE", "-r", "24000", "-c", "1", "-t", "raw", "--buffer-time=40000"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
}
