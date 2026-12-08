package led

import "testing"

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
	ring[0] = [3]uint8{255, 0, 0}   // red
	ring[1] = [3]uint8{0, 255, 0}   // green
	ring[2] = [3]uint8{0, 0, 255}   // blue
	ring[3] = [3]uint8{255, 255, 255}

	frame := buildPixelFrame(ring, 255)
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
	half := buildPixelFrame(ring, 128)
	if half[2] != 128 || half[4] != 128 || half[6] != 128 {
		t.Fatalf("brightness 128 should scale 255 to 128, got %v", half[:9])
	}
	off := buildPixelFrame(ring, 0)
	for i, v := range off {
		if v != 0 {
			t.Fatalf("brightness 0: frame[%d] = %d, want 0", i, v)
		}
	}
}
