package turen

import (
	"encoding/binary"
	"testing"
)

func frameWithType(raw int32) []byte {
	b := make([]byte, 52)
	binary.LittleEndian.PutUint32(b[0:], 0x76543210) // magic slot
	binary.LittleEndian.PutUint32(b[12:], uint32(raw))
	return b
}

func TestEventType(t *testing.T) {
	cases := []struct {
		raw  int32
		want int
	}{
		{20, 20},          // LocalAwake, clean
		{100, 100},        // Outserver Ready, clean
		{30, 30},          // LocalStart, clean
		{-1400897516, 20}, // LocalAwake, 0xac800014 packed (observed on device)
		{-1400897526, 10}, // Comming, 0xac80000a packed (observed on device)
		{-1, 255},         // garbage falls back to low byte
	}
	for _, tc := range cases {
		if got := EventType(frameWithType(tc.raw)); got != tc.want {
			t.Errorf("EventType(raw=%#x) = %d, want %d", tc.raw, got, tc.want)
		}
	}
	if got := EventType([]byte{1, 2, 3}); got != -1 {
		t.Errorf("EventType(short) = %d, want -1", got)
	}
}
