package music

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Fake aplay in PATH captures argv + stdin: verifies the aplay sink
// backend end to end (48k stereo raw to hw:0,2) and that Stop kills
// the sink (the wake-barge-in path: controller pauseMusicPlayback ->
// StreamPlayer.Stop, generation handshake lives in the controller).
func TestStreamPlayerAplaySinkAndStop(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	pcmFile := filepath.Join(dir, "pcm")
	script := "#!/bin/sh\nprintf \"%s\n\" \"$@\" > " + argsFile + "\nexec cat > " + pcmFile + "\n"
	if err := os.WriteFile(filepath.Join(dir, "aplay"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XIAOYA_PLAYBACK_SINK", "aplay")

	chunk := make([]byte, 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stream.pcm" {
			http.NotFound(w, r)
			return
		}
		fl := w.(http.Flusher)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()

	p := NewStreamPlayer(true)
	p.Start(srv.URL)
	defer p.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if st, err := os.Stat(pcmFile); err == nil && st.Size() >= 8192 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no PCM reached fake aplay")
		}
		time.Sleep(20 * time.Millisecond)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hw:0,2", "S16_LE", "48000", "raw"} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("aplay args %q missing %q", args, want)
		}
	}
	p.Stop()
	if p.IsActive() {
		t.Fatal("player still active after Stop")
	}
	st1, _ := os.Stat(pcmFile)
	time.Sleep(150 * time.Millisecond)
	st2, _ := os.Stat(pcmFile)
	if st1.Size() != st2.Size() {
		t.Fatalf("sink kept receiving after Stop: %d -> %d", st1.Size(), st2.Size())
	}
}
