package turen

import (
	"encoding/binary"
	"math"
	"net"
	"testing"
	"time"
)

func TestConvertSample(t *testing.T) {
	cases := []struct {
		in   float32
		want int16
	}{
		{0, 0},
		{1.0, 6000},     // speech RMS unit lands healthy
		{-1.0, -6000},   // symmetric
		{0.02, 119},     // room-noise floor stays low (float32 0.02 is 0.019999…)
		{4.0, 24000},    // knee boundary: 4*6000 = 24000, uncompressed
		{25.0, 32767},   // shout peak: 24000+(150000-24000)*0.1 = 36600, clamped
		{1000.0, 32767}, // absurd input still clamps
		{-1000.0, -32768},
		{float32(math.NaN()), 0},        // NaN wire sample is silence
		{float32(math.Inf(1)), 32767},   // +Inf clamps full-scale
		{float32(math.Inf(-1)), -32768}, // -Inf clamps full-scale
	}
	for _, tc := range cases {
		if got := ConvertSample(tc.in); got != tc.want {
			t.Errorf("ConvertSample(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestTapClientStreamsFrames runs the client against a fake tap
// server that speaks the BF.out wire format: 1024-byte header in,
// then unframed 640-byte float32 blocks out.
func TestTapClientStreamsFrames(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		hdr := make([]byte, headerLen)
		if _, err := readFullPlain(conn, hdr); err != nil {
			return
		}
		block := make([]byte, tapBlockBytes)
		for i := 0; i < tapSamplesBlock; i++ {
			binary.LittleEndian.PutUint32(block[i*4:], math.Float32bits(0.5))
		}
		for {
			if _, err := conn.Write(block); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	frames := make(chan TapFrame, 64)
	client := &TapClient{
		Addr:    ln.Addr().String(),
		OnFrame: func(f TapFrame) { frames <- f },
	}
	stop := make(chan struct{})
	defer close(stop)
	go client.Run(stop)

	select {
	case f := <-frames:
		if len(f.PCM) != tapSamplesBlock*tapBlocksPerFrame*2 {
			t.Fatalf("frame PCM len = %d, want %d", len(f.PCM), tapSamplesBlock*tapBlocksPerFrame*2)
		}
		// Constant 0.5 input -> every sample is 0.5*6000 = 3000.
		for i := 0; i < len(f.PCM); i += 2 {
			if got := int16(binary.LittleEndian.Uint16(f.PCM[i:])); got != 3000 {
				t.Fatalf("sample %d = %d, want 3000", i/2, got)
			}
		}
		if math.Abs(f.RMS-3000) > 1 {
			t.Fatalf("frame RMS = %v, want 3000", f.RMS)
		}
		if f.Peak != 3000 {
			t.Fatalf("frame peak = %v, want 3000", f.Peak)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no frame received from tap client")
	}

	deadline := time.Now().Add(3 * time.Second)
	for !client.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !client.Connected() {
		t.Fatal("client should report connected")
	}
	if st := client.Stats(); st.TotalBlocks < tapBlocksPerFrame {
		t.Fatalf("stats total blocks = %d, want >= %d", st.TotalBlocks, tapBlocksPerFrame)
	}
}

func readFullPlain(conn net.Conn, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := conn.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
