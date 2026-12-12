package led

import (
	"testing"
	"time"
)

func TestBlinkOn(t *testing.T) {
	// 2.5 Hz, 50% duty: on for [0, 0.2s), off for [0.2s, 0.4s), repeat.
	if !blinkOn(0) || !blinkOn(0.19) {
		t.Fatal("blink should be on at the start of a cycle")
	}
	if blinkOn(0.21) || blinkOn(0.39) {
		t.Fatal("blink should be off in the second half of a cycle")
	}
	if !blinkOn(0.41) {
		t.Fatal("blink should be on again in the next cycle")
	}
}

func TestBuildPixelFrame(t *testing.T) {
	var ring [numRingLEDs][3]uint8
	ring[0] = [3]uint8{255, 0, 0} // red
	ring[1] = [3]uint8{0, 255, 0} // green
	ring[2] = [3]uint8{0, 0, 255} // blue
	ring[3] = [3]uint8{255, 255, 255}

	frame := buildChannelFrame(ring, 255)
	// Wire order per LED is B,G,R (verified on hardware).
	want := [12]byte{
		0, 0, 255, // LED0 red
		0, 255, 0, // LED1 green
		255, 0, 0, // LED2 blue
		255, 255, 255, // LED3 white
	}
	for i, w := range want {
		if frame[i] != w {
			t.Fatalf("frame[%d] = %d, want %d (frame %v)", i, frame[i], w, frame)
		}
	}
	for i := 12; i < len(frame); i++ {
		if frame[i] != 0 {
			t.Fatalf("frame[%d] = %d, want 0", i, frame[i])
		}
	}

	// Global brightness scales every channel; 0 turns the ring off.
	half := buildChannelFrame(ring, 128)
	if half[2] != 128 || half[4] != 128 || half[6] != 128 {
		t.Fatalf("brightness 128 should scale 255 to 128, got %v", half[:9])
	}
	off := buildChannelFrame(ring, 0)
	for i, v := range off {
		if v != 0 {
			t.Fatalf("brightness 0: frame[%d] = %d, want 0", i, v)
		}
	}
}

func TestButtonLEDState(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Nothing pressed, not muted: all backlights off.
	st := buttonLEDState(false, nil, now)
	for name, v := range st {
		if v != 0 {
			t.Fatalf("idle: %s = %d, want 0", name, v)
		}
	}

	// Muted: mic LED held on, others off.
	st = buttonLEDState(true, nil, now)
	if st[ButtonMic] != 255 {
		t.Fatalf("muted: mic LED = %d, want 255", st[ButtonMic])
	}
	if st[ButtonVolUp] != 0 || st[ButtonVolDown] != 0 || st[ButtonPlayPause] != 0 {
		t.Fatalf("muted: other backlights should stay off, got %v", st)
	}

	// Active flash lights only that button; expired flash lights none.
	flashes := map[string]time.Time{
		ButtonVolUp: now.Add(200 * time.Millisecond),
		ButtonMic:   now.Add(-time.Second),
	}
	st = buttonLEDState(false, flashes, now)
	if st[ButtonVolUp] != 255 {
		t.Fatalf("flash: vol+ LED = %d, want 255", st[ButtonVolUp])
	}
	if st[ButtonMic] != 0 {
		t.Fatalf("expired flash: mic LED = %d, want 0", st[ButtonMic])
	}
}

func TestSlowBlinkOn(t *testing.T) {
	// Bluetooth pairing blink: 1 Hz, 50% duty.
	if !slowBlinkOn(0) || !slowBlinkOn(0.49) {
		t.Fatalf("slow blink should be on in first half second")
	}
	if slowBlinkOn(0.5) || slowBlinkOn(0.99) {
		t.Fatalf("slow blink should be off in second half second")
	}
	if !slowBlinkOn(1.0) || slowBlinkOn(1.5) {
		t.Fatalf("slow blink should repeat every second")
	}
}
