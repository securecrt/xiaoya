package led

import "testing"

func TestQuantizeLED(t *testing.T) {
	cases := map[uint8]uint8{
		0:   0,
		3:   0,
		4:   8,
		40:  40,
		100: 104,
		220: 224,
		251: 248,
		252: 255,
		255: 255,
	}
	for in, want := range cases {
		if got := quantizeLED(in); got != want {
			t.Errorf("quantizeLED(%d) = %d, want %d", in, got, want)
		}
	}
}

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
