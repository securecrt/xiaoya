package wake

import (
	"encoding/binary"
	"net"
	"path/filepath"
	"testing"
	"time"

	"xiaoya-ai/internal/turen"
)

func frame(typ byte, seq uint32, payload []byte) []byte {
	return encodeFrame(typ, seq, payload)
}

func TestClientWakeAndAudio(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "w.sock")
	ln, err := net.Listen("unix", sock)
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
		buf := make([]byte, 4096)
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = conn.Read(buf) // HELLO
		conn.Write(frame(msgHello, 0, []byte(`{"engine":"sherpa-kws","keywords":["小雅小雅"]}`)))
		pcm := make([]byte, 1280)
		for i := 0; i < 640; i++ {
			binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(1000)))
		}
		conn.Write(frame(msgAudio, 1, pcm))
		conn.Write(frame(msgAudio, 3, pcm)) // seq gap of 1
		conn.Write(frame(msgWake, 0, []byte(`{"keyword":"小雅小雅"}`)))
		time.Sleep(300 * time.Millisecond)
	}()
	woke := make(chan string, 1)
	frames := make(chan turen.TapFrame, 4)
	c := &Client{Socket: sock,
		OnWake:  func(k string) { woke <- k },
		OnFrame: func(f turen.TapFrame) { frames <- f }}
	stop := make(chan struct{})
	defer close(stop)
	go c.Run(stop)
	select {
	case k := <-woke:
		if k != "小雅小雅" {
			t.Fatalf("keyword %q", k)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no wake")
	}
	if len(frames) != 2 {
		t.Fatalf("frames %d", len(frames))
	}
	f := <-frames
	if f.RMS != 1000 || len(f.PCM) != 1280 {
		t.Fatalf("frame rms=%v len=%d", f.RMS, len(f.PCM))
	}
	if st := c.Stats(); st.DroppedSeq != 1 || st.Engine != "sherpa-kws" {
		t.Fatalf("stats %+v", st)
	}
}

// encodeFrame is shared with the fake daemon above, so pin the
// wire layout independently here: magic, version, type, payload
// length, seq, then payload — all little-endian.
func TestEncodeFrameLayout(t *testing.T) {
	got := encodeFrame(msgAudio, 0x01020304, []byte{0xAA, 0xBB})
	want := []byte{
		0x41, 0x58, // magic 0x5841 LE
		1,        // version
		msgAudio, // type
		2, 0,     // payload len LE
		0, 0, // flags
		0x04, 0x03, 0x02, 0x01, // seq LE
		0x00, 0x00, 0x00, 0x00, // t_ms
		0xAA, 0xBB,
	}
	if len(got) != len(want) {
		t.Fatalf("frame len = %d, want %d (% x)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frame[%d] = %#x, want %#x (frame % x)", i, got[i], want[i], got)
		}
	}
	// Oversize payload truncates to what the length field can say.
	big := encodeFrame(msgControl, 0, make([]byte, 0x10000))
	if len(big) != headerLen+0xFFFF {
		t.Fatalf("oversize frame len = %d, want %d", len(big), headerLen+0xFFFF)
	}
	if n := int(binary.LittleEndian.Uint16(big[4:])); n != 0xFFFF {
		t.Fatalf("oversize declared len = %d, want %d", n, 0xFFFF)
	}
}
