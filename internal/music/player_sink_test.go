package music

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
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

// Regression (2026-12-12 16:48): pausing mid-playback diverted
// chunks into the prebuffer branch, which never closed the sink,
// so music aplay held the single playback device against
// conversation TTS (sink died busy). Pause must return only
// after the sink process has exited and released the device;
// Resume must reopen it and keep playing.
func TestPumpPauseReleasesSink(t *testing.T) {
	dir := t.TempDir()
	startedFile := filepath.Join(dir, "started")
	exitedFile := filepath.Join(dir, "exited")
	pcmFile := filepath.Join(dir, "pcm")
	aplay := "#!/bin/sh\n" +
		"echo start >> " + startedFile + "\n" +
		"trap 'echo exit >> " + exitedFile + "' EXIT\n" +
		"cat >> " + pcmFile + "\n"
	if err := os.WriteFile(filepath.Join(dir, "aplay"), []byte(aplay), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XIAOYA_PLAYBACK_SINK", "aplay")

	p := NewLocalPlayer(true)
	s := &playSession{done: make(chan struct{}), pauseNotify: make(chan struct{}, 1)}
	s.pauseCond = sync.NewCond(&s.pauseMu)
	p.session = s
	srcR, srcW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pumpDone := make(chan error, 1)
	go func() {
		pumpDone <- p.pumpPCM(ctx, s, srcR, newResampler(44100, 48000), &spectrumAnalyzer{})
	}()
	chunk := make([]byte, 44100*4/10) // 0.1 s stereo s16 at 44.1k
	if _, err := srcW.Write(chunk); err != nil {
		t.Fatal(err)
	}
	waitFor := func(path string, lines int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(path); err == nil &&
				bytes.Count(b, []byte("\n")) >= lines {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s never reached %d lines", path, lines)
	}
	waitFor(startedFile, 1)
	// Feed more PCM while paused: this is the prebuffer path
	// that used to leave the sink open.
	pauseDone := make(chan bool, 1)
	go func() { pauseDone <- p.Pause() }()
	select {
	case <-pauseDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Pause never returned (sink release handshake stuck)")
	}
	// Pause returned => sink must already have exited.
	if b, err := os.ReadFile(exitedFile); err != nil || bytes.Count(b, []byte("\n")) < 1 {
		t.Fatalf("Pause returned but sink not exited: %q %v", b, err)
	}
	if _, err := srcW.Write(chunk); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if b, _ := os.ReadFile(startedFile); bytes.Count(b, []byte("\n")) != 1 {
		t.Fatalf("sink reopened while paused: %q", b)
	}
	p.Resume()
	if _, err := srcW.Write(chunk); err != nil {
		t.Fatal(err)
	}
	waitFor(startedFile, 2)
	// Second wake: pause again, sink must release again.
	go func() { pauseDone <- p.Pause() }()
	select {
	case <-pauseDone:
	case <-time.After(5 * time.Second):
		t.Fatal("second Pause never returned")
	}
	waitFor(exitedFile, 2)
	p.Resume()
	_ = srcW.Close()
	select {
	case err := <-pumpDone:
		if err != nil {
			t.Fatalf("pump: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pump never finished")
	}
}
