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
	hdr := make([]byte, headerLen)
	binary.LittleEndian.PutUint16(hdr[0:], magic)
	hdr[2] = version
	hdr[3] = typ
	binary.LittleEndian.PutUint16(hdr[4:], uint16(len(payload)))
	binary.LittleEndian.PutUint32(hdr[8:], seq)
	return append(hdr, payload...)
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
