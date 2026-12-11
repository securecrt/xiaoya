package audio

import (
	"errors"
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
