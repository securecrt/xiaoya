package music

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// setupFakePipeline installs a fake faad (0.5 s WAV) and the
// given fake aplay script, and serves a minimal m4a.
func setupFakePipeline(t *testing.T, aplayScript string) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	faadScript := "#!/usr/bin/env python3\n" +
		"import sys,struct,math\n" +
		"sys.stdin.buffer.read()\n" +
		"frames=22050\n" +
		"pcm=bytearray()\n" +
		"for i in range(frames):\n" +
		"    v=int(0.5*32767*math.sin(2*math.pi*440*i/44100))\n" +
		"    pcm+=struct.pack(\x27<hh\x27,v,v)\n" +
		"hdr=b\x27RIFF\x27+struct.pack(\x27<I\x27,36+len(pcm))+b\x27WAVEfmt \x27+struct.pack(\x27<IHHIIHH\x27,16,1,2,44100,44100*4,4,16)+b\x27data\x27+struct.pack(\x27<I\x27,len(pcm))\n" +
		"sys.stdout.buffer.write(hdr+pcm)\n"
	if err := os.WriteFile(filepath.Join(dir, "faad"), []byte(faadScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "aplay"), []byte(aplayScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XIAOYA_PLAYBACK_SINK", "aplay")
	t.Setenv("XIAOYA_FAAD_PATH", filepath.Join(dir, "faad"))
	frames := make([][]byte, 22)
	for i := range frames {
		frames[i] = bytes.Repeat([]byte{byte(i)}, 200)
	}
	m4a := buildTestM4A(frames)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "track.m4a", time.Time{}, bytes.NewReader(m4a))
	}))
	t.Cleanup(srv.Close)
	return srv, dir
}

func waitFinished(t *testing.T, finished chan error) {
	t.Helper()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("finished with error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("track never finished (frozen session?)")
	}
}

// A sink that dies on open (playback device busy, e.g. TTS still
// holding it) must be reopened until it succeeds; the session
// must not freeze in "playing" with position stuck.
func TestLocalPlayerSinkBusyRetry(t *testing.T) {
	pcmFile := filepath.Join(t.TempDir(), "pcm")
	countFile := filepath.Join(t.TempDir(), "count")
	aplay := "#!/bin/sh\n" +
		"n=$(cat " + countFile + " 2>/dev/null || echo 0)\n" +
		"n=$((n+1)); echo $n > " + countFile + "\n" +
		"if [ $n -le 3 ]; then echo device busy >&2; exit 1; fi\n" +
		"exec cat >> " + pcmFile + "\n"
	srv, _ := setupFakePipeline(t, aplay)
	finished := make(chan error, 1)
	p := NewLocalPlayer(true)
	p.SetCallbacks(nil, nil, func(_ string, _ uint64, _ float64, err error) { finished <- err })
	p.Play(srv.URL, Track{ID: "t1", DurationSeconds: 1}, 7, 0, false)
	waitFinished(t, finished)
	pcm, err := os.ReadFile(pcmFile)
	if err != nil {
		t.Fatal(err)
	}
	if frames := len(pcm) / 4; frames < 20000 {
		t.Fatalf("sink frames %d, want most of 24000 after retries", frames)
	}
}

// A session created paused (track requested mid-conversation)
// must not open the sink until Resume.
func TestLocalPlayerStartPausedOpensNoSink(t *testing.T) {
	dir := t.TempDir()
	startedFile := filepath.Join(dir, "started")
	pcmFile := filepath.Join(dir, "pcm")
	aplay := "#!/bin/sh\ntouch " + startedFile + "\nexec cat >> " + pcmFile + "\n"
	srv, _ := setupFakePipeline(t, aplay)
	finished := make(chan error, 1)
	p := NewLocalPlayer(true)
	p.SetCallbacks(nil, nil, func(_ string, _ uint64, _ float64, err error) { finished <- err })
	p.Play(srv.URL, Track{ID: "t1", DurationSeconds: 1}, 7, 0, true)
	time.Sleep(700 * time.Millisecond)
	if _, err := os.Stat(startedFile); !os.IsNotExist(err) {
		t.Fatal("sink opened while start-paused")
	}
	if snap := p.Snapshot(); snap.State != "paused" {
		t.Fatalf("state %q, want paused", snap.State)
	}
	p.Resume()
	waitFinished(t, finished)
	if _, err := os.Stat(startedFile); err != nil {
		t.Fatal("sink never opened after resume")
	}
}
