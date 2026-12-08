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
