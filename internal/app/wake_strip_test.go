package app

import "testing"

// On a wake start all pre-roll audio (the wake word and anything
// buffered before the session is ready) must be discarded, never
// sent to Gemini. Manual starts keep their pre-roll.
func TestWakePrerollDiscarded(t *testing.T) {
	c := &Controller{preroll: &prerollBuffer{}, wakeDiscardPreroll: true}
	for i := 0; i < 10; i++ {
		c.preroll.push(make([]byte, 1280))
	}
	c.flushPrerollLocked(nil)
	if c.preroll != nil {
		t.Fatal("preroll not cleared after wake discard flush")
	}
	if c.wakeDiscardPreroll {
		t.Fatal("wakeDiscardPreroll not cleared after flush")
	}
}

func TestManualPrerollKept(t *testing.T) {
	c := &Controller{preroll: &prerollBuffer{}}
	c.preroll.push(make([]byte, 1280))
	if c.preroll.len() != 1 || c.preroll.durationMs() != 40 {
		t.Fatalf("manual preroll len=%d ms=%d, want 1/40", c.preroll.len(), c.preroll.durationMs())
	}
	c.discardPrerollLocked()
	if c.preroll != nil {
		t.Fatal("preroll not cleared after discard")
	}
}
