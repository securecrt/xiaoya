package app

import "testing"

// The raw Master scale is the stock 120..220 on every frontend
// (mainline AD82584F included, via the stock invert=1); 0 is
// silence below the audible minimum.
func TestVolumeRange(t *testing.T) {
	c := &Controller{}
	min, max := c.VolumeRange()
	if min != 120 || max != 220 {
		t.Errorf("VolumeRange() = %d,%d; want 120,220", min, max)
	}
}

func TestClampVolume(t *testing.T) {
	tests := []struct{ in, want int }{
		{-5, 0},
		{0, 0}, // silence below the audible minimum stays allowed
		{3, 3},
		{120, 120},
		{170, 170},
		{220, 220},
		{999, 220},
	}
	for _, tc := range tests {
		if got := clampVolume(tc.in); got != tc.want {
			t.Errorf("clampVolume(%d) = %d; want %d", tc.in, got, tc.want)
		}
	}
}

func TestVolumePctConversion(t *testing.T) {
	if got := volumePctToRaw(0); got != 0 {
		t.Errorf("pctToRaw(0) = %d; want 0", got)
	}
	if got := volumePctToRaw(50); got != 170 {
		t.Errorf("pctToRaw(50) = %d; want 170", got)
	}
	if got := volumePctToRaw(100); got != 220 {
		t.Errorf("pctToRaw(100) = %d; want 220", got)
	}
	if got := volumeRawToPct(170); got != 50 {
		t.Errorf("rawToPct(170) = %d; want 50", got)
	}
	if got := volumeRawToPct(120); got != 1 {
		t.Errorf("rawToPct(120) = %d; want 1", got)
	}
	if got := volumeRawToPct(220); got != 100 {
		t.Errorf("rawToPct(220) = %d; want 100", got)
	}
	if got := volumeRawToPct(0); got != 0 {
		t.Errorf("rawToPct(0) = %d; want 0", got)
	}
}
