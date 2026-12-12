package app

import (
	"log"
	"time"

	"xiaoya-ai/internal/gemini"
)

// Pre-roll buffering closes the gap between the wake word and a
// session that can actually hear: mic frames that arrive while the
// Gemini connection is being established (and, for a wake start,
// while the spoken ack holds the mic) are buffered locally instead
// of dropped or replaced with silence, then flushed to the session
// in order once the mic truly opens. Speech that starts the moment
// the user hears the wake word therefore reaches the model intact,
// even though the ready beep/LED now wait for setupComplete.
//
// The cap is a few seconds of 16 kHz mono s16 (32 KB/s): far longer
// than a healthy connect+ack, small enough to be irrelevant on a
// 256 MB device. Overflow drops the oldest frames — the tail of a
// very long early utterance is worth more than its head.
const prerollMaxBytes = 5 * 16000 * 2

type prerollBuffer struct {
	frames  [][]byte
	bytes   int
	dropped int // frames discarded by the cap
}

func (b *prerollBuffer) push(pcm []byte) {
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	b.frames = append(b.frames, cp)
	b.bytes += len(cp)
	for b.bytes > prerollMaxBytes && len(b.frames) > 1 {
		b.bytes -= len(b.frames[0])
		b.frames = b.frames[1:]
		b.dropped++
	}
}

// durationMs is the buffered audio length: 16 kHz s16 mono is
// 32 bytes per millisecond.
func (b *prerollBuffer) durationMs() int64 {
	return int64(b.bytes / 32)
}

func (b *prerollBuffer) len() int { return len(b.frames) }

// drain returns the buffered frames in arrival order and empties
// the buffer.
func (b *prerollBuffer) drain() [][]byte {
	frames := b.frames
	b.frames = nil
	b.bytes = 0
	return frames
}

// flushPrerollLocked sends every buffered frame to sess in order
// and disarms the buffer. Caller holds c.mu; SendAudio only queues
// (the session queue is sized to hold a full pre-roll burst), so
// this never blocks on the network. Live mic frames cannot overtake
// the burst: onMicFrame routes through the buffer until this runs,
// and both hold c.mu around the transition.
func (c *Controller) flushPrerollLocked(sess *gemini.Session) {
	if c.preroll == nil {
		return
	}
	buf := c.preroll
	c.preroll = nil
	if c.wakeDiscardPreroll {
		c.wakeDiscardPreroll = false
		log.Printf("wake strip: discarded %d preroll frames (%dms) buffered before session ready; only live audio after the beep reaches gemini",
			buf.len(), buf.durationMs())
		if tr := c.activeLatencyTraceLocked(); tr != nil {
			c.lastLatency.BufferedMs = 0
			c.lastLatency.BufferedFrames = 0
			c.lastLatency.BufferedDropped = buf.len()
			c.lastLatency.PrerollFlushMs = tr.since(time.Now())
			if c.lastLatency.MicOpenMs < 0 {
				c.lastLatency.MicOpenMs = c.lastLatency.PrerollFlushMs
			}
		}
		return
	}
	bufferedMs := buf.durationMs()
	frames := buf.drain()
	if tr := c.activeLatencyTraceLocked(); tr != nil {
		c.lastLatency.BufferedMs = bufferedMs
		c.lastLatency.BufferedFrames = len(frames)
		c.lastLatency.BufferedDropped = buf.dropped
		c.lastLatency.PrerollFlushMs = tr.since(time.Now())
		if c.lastLatency.MicOpenMs < 0 {
			c.lastLatency.MicOpenMs = c.lastLatency.PrerollFlushMs
		}
	}
	if sess == nil {
		return
	}
	for _, f := range frames {
		_ = sess.SendAudio(f)
	}
}

// discardPrerollLocked drops the buffer without sending (connect
// failure, mute, stop): the speech it held has nowhere to go.
func (c *Controller) discardPrerollLocked() {
	c.wakeDiscardPreroll = false
	if c.preroll == nil {
		return
	}
	if tr := c.activeLatencyTraceLocked(); tr != nil && c.lastLatency.BufferedMs < 0 {
		c.lastLatency.BufferedMs = c.preroll.durationMs()
		c.lastLatency.BufferedFrames = c.preroll.len()
		c.lastLatency.BufferedDropped = c.preroll.dropped
	}
	c.preroll = nil
}
