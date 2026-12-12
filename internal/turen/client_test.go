package turen

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestParseEventLocalAwake(t *testing.T) {
	// Captured shape: type 100/30 frames are 39-byte bodies with
	// type at offset 12 and empty strings.
	b := make([]byte, 39)
	binary.LittleEndian.PutUint32(b[12:], 20)
	typ, strs, ok := parseEvent(b)
	if !ok || typ != 20 || len(strs) != 0 {
		t.Fatalf("typ=%d strs=%q ok=%v", typ, strs, ok)
	}
	// With one string field.
	b = make([]byte, 32)
	binary.LittleEndian.PutUint32(b[12:], 20)
	s := "xiaoya\x00"
	b = binary.LittleEndian.AppendUint16(b, uint16(len(s)))
	b = append(b, s...)
	typ, strs, ok = parseEvent(b)
	if !ok || typ != 20 || len(strs) != 1 || strs[0] != "xiaoya" {
		t.Fatalf("typ=%d strs=%q ok=%v", typ, strs, ok)
	}
	// Packed high bytes: Comming captured live as 0xaf00000a,
	// LocalAwake in an earlier capture as 0xac800000|20. The
	// low byte is the type.
	for packed, want := range map[uint32]int32{0xaf00000a: 10, 0xac800014: 20, 100: 100, 30: 30} {
		b = make([]byte, 39)
		binary.LittleEndian.PutUint32(b[12:], packed)
		typ, _, ok = parseEvent(b)
		if !ok || typ != want {
			t.Fatalf("packed %#x: typ=%d want %d ok=%v", packed, typ, want, ok)
		}
	}
	if _, _, ok := parseEvent([]byte{1, 2}); ok {
		t.Fatal("short body must not parse")
	}
}

func TestAppendFloatBlockClamps(t *testing.T) {
	block := make([]byte, 640)
	for i, f := range []float32{0, 25, 64, 100, -100} {
		binary.LittleEndian.PutUint32(block[i*4:], math.Float32bits(f))
	}
	pcm := appendFloatBlock(nil, block)
	if len(pcm) != 320 {
		t.Fatalf("len=%d", len(pcm))
	}
	got := func(i int) int16 { return int16(binary.LittleEndian.Uint16(pcm[i*2:])) }
	if got(0) != 0 || got(2) != 32767 || got(3) != 32767 || got(4) != -32768 {
		t.Fatalf("samples %d %d %d %d", got(0), got(2), got(3), got(4))
	}
	if got(1) != 12800 {
		t.Fatalf("wire 25 = %d, want 12800 (x512 stock scale)", got(1))
	}
}
