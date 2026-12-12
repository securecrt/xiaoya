package music

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Whole-track in-memory playback: the player downloads the current
// MP3, decodes it to the aplay sink, and prefetches the next track
// while playing. Fake aplay in PATH captures argv + stdin.
func TestStreamPlayerWholeTrackAndPrefetch(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	pcmFile := filepath.Join(dir, "pcm")
	script := "#!/bin/sh\nprintf \"%s\n\" \"$@\" > " + argsFile + "\nexec cat > " + pcmFile + "\n"
	if err := os.WriteFile(filepath.Join(dir, "aplay"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XIAOYA_PLAYBACK_SINK", "aplay")

	mp3Bytes, err := os.ReadFile("testdata/tone.mp3")
	if err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int32
	track := func(id string) Track { return Track{ID: id, Title: id, DurationSeconds: 2} }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			st := Status{
				State:      "playing",
				Track:      &Track{ID: "a", Title: "a", DurationSeconds: 2},
				QueueIndex: 0,
				QueueLen:   2,
				Queue:      []Track{track("a"), track("b")},
			}
			_ = json.NewEncoder(w).Encode(st)
		case "/track.mp3":
			downloads.Add(1)
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(mp3Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewStreamPlayer(true)
	p.Start(srv.URL)
	defer p.Stop()
	deadline := time.Now().Add(8 * time.Second)
	for {
		st, err := os.Stat(pcmFile)
		// 2 s of 48 kHz stereo S16 is 384000 bytes; decoded MP3
		// lands close to that (encoder padding aside).
		if err == nil && st.Size() > 300000 && downloads.Load() >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pcm=%v downloads=%d, want whole track decoded + next prefetched",
				st, downloads.Load())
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
}
