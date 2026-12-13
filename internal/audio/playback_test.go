package audio

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestWritePCMTaggedQueuesTag(t *testing.T) {
	p := NewPlayback()
	p.WritePCM([]byte{1, 0, 2, 0})
	p.WritePCMTagged([]byte{3, 0, 4, 0}, "latency-1")
	first := <-p.queue
	second := <-p.queue
	if first.tag != "" || second.tag != "latency-1" {
		t.Fatalf("tags = %q/%q, want empty/latency-1", first.tag, second.tag)
	}
	if len(second.pcm) != 4 || second.pcm[0] != 3 {
		t.Fatalf("tagged pcm = %v", second.pcm)
	}
}

func TestChimeErrorDiffersFromStart(t *testing.T) {
	// Both must synthesize non-empty audio; exact tones are a
	// device-feel choice, but error must not be the ready beep.
	p := NewPlayback()
	p.PlayChime(ChimeStart)
	p.PlayChime(ChimeError)
	start := <-p.queue
	errChime := <-p.queue
	if len(start.pcm) == 0 || len(errChime.pcm) == 0 {
		t.Fatal("empty chime")
	}
	if len(start.pcm) == len(errChime.pcm) {
		t.Fatal("error chime has same length as start chime")
	}
}

// A chunk queued before Flush must never reach a sink afterwards:
// the loop drops it as stale instead of starting a fresh process
// for it (which would resurrect flushed audio after a barge-in).
func TestFlushInvalidatesQueuedChunk(t *testing.T) {
	p := NewPlayback()
	p.WritePCM([]byte{1, 0, 2, 0})
	stale := <-p.queue // as if the loop dequeued it just before Flush
	p.Flush()
	if err := p.writeToSink(stale); !errors.Is(err, errStaleChunk) {
		t.Fatalf("writeToSink(stale) = %v, want errStaleChunk", err)
	}
	p.mu.Lock()
	cmd := p.cmd
	p.mu.Unlock()
	if cmd != nil {
		t.Fatal("stale chunk started a sink process")
	}
	// Audio queued after Flush carries the new generation.
	p.WritePCM([]byte{3, 0, 4, 0})
	fresh := <-p.queue
	p.mu.Lock()
	gen := p.gen
	p.mu.Unlock()
	if fresh.gen != gen {
		t.Fatalf("fresh chunk gen = %d, want current %d", fresh.gen, gen)
	}
}

// Start/Stop must be idempotent and order-safe: Stop before Start
// returns (no loop to wait for), double Start spawns one loop,
// double Stop does not panic, and writes after Stop queue nothing.
func TestPlaybackStartStopLifecycle(t *testing.T) {
	stopWithin := func(p *Playback) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			p.Stop()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return")
		}
	}

	never := NewPlayback()
	stopWithin(never) // before Start: must not wait on doneCh
	never.Start()     // after Stop: no-op, spawns no loop
	stopWithin(never)

	p := NewPlayback()
	p.Start()
	p.Start() // second Start: no second loop (would double-close doneCh)
	stopWithin(p)
	stopWithin(p) // second Stop: no double close of stopCh
	p.WritePCM([]byte{1, 0})
	if len(p.queue) != 0 {
		t.Fatal("WritePCM after Stop queued audio")
	}
}

// Drain must wait for the FIFO barrier: with the loop not running
// the barrier cannot be reached, so Drain times out instead of
// reporting drained early (the farewell-truncation bug). Flush
// dropping the barrier must unblock the waiter.
func TestDrainBarrierAndFlush(t *testing.T) {
	p := NewPlayback()
	p.started = true // pretend loop exists; do not run it
	if p.Drain(100 * time.Millisecond) {
		t.Fatal("Drain reported drained with barrier still queued")
	}
	done := make(chan bool, 1)
	go func() { done <- p.Drain(5 * time.Second) }()
	// Wait for the barrier to land in the queue, then Flush.
	deadline := time.Now().Add(2 * time.Second)
	for len(p.queue) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	p.Flush()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Flush did not unblock Drain")
	}
}

// Drain on a running loop with no audio returns promptly, and
// Drain before Start is a no-op success.
func TestDrainIdle(t *testing.T) {
	p := NewPlayback()
	if !p.Drain(time.Second) {
		t.Fatal("Drain before Start should succeed")
	}
	p.Start()
	defer p.Stop()
	if !p.Drain(2 * time.Second) {
		t.Fatal("Drain on idle loop should succeed")
	}
}

// A sink that dies on open (device busy) must not silently eat
// the chunk: its stdin pipe absorbs writes, so detection is by
// exit in the open grace period, then the same chunk is retried
// on a fresh sink. Fake aplay fails busy once, then records.
func TestWriteToSinkRetriesBusyDeath(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/out.raw"
	marker := dir + "/failed-once"
	script := "#!/bin/sh\n" +
		"if [ ! -f " + marker + " ]; then touch " + marker +
		"; echo 'aplay: audio open error: Device or resource busy' >&2; exit 1; fi\n" +
		"cat >> " + out + "\n"
	if err := os.WriteFile(dir+"/aplay", []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XIAOYA_PLAYBACK_SINK", "aplay")

	p := NewPlayback()
	p.Start()
	defer p.Stop()
	p.WritePCM([]byte{1, 0, 2, 0, 3, 0, 4, 0})
	if !p.Drain(5 * time.Second) {
		t.Fatal("Drain timed out")
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("sink output missing: %v", err)
	}
	// 24k mono chunk upsampled 2x for the aplay sink: 8 -> 16 bytes.
	if len(got) != 16 {
		t.Fatalf("sink got %d bytes, want 16 (chunk retried intact)", len(got))
	}
}
