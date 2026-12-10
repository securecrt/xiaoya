package audio

import "testing"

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
