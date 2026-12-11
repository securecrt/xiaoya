package app

import (
	"fmt"
	"log"
	"strings"
	"time"

	"xiaoya-ai/internal/gemini"
)

// SessionLatency is the stage breakdown of one cold session start:
// where the time between the wake event (or a manual/text start)
// and the first audible answer actually went. All stage values are
// milliseconds since the origin event; -1 means the stage has not
// happened (yet, or at all — e.g. ack stages when the wake ack is
// disabled, transcript for a typed question). Exposed in the debug
// payload so the 系统 tab can show the last start without log access.
type SessionLatency struct {
	Source            string `json:"source,omitempty"` // "wake", "start", or "text"
	StartedAt         string `json:"started_at,omitempty"`
	Complete          bool   `json:"complete"` // first answer chunk reached pacat
	PreconnectMs      int64  `json:"preconnect_ms"`
	ConnectMs         int64  `json:"connect_ms"` // connect start -> setupComplete, all attempts
	DialMs            int64  `json:"dial_ms"`    // DNS/TCP/TLS/WebSocket, summed over attempts
	DNSMs             int64  `json:"dns_ms"`     // dial segment: name resolution
	TCPMs             int64  `json:"tcp_ms"`     // dial segment: TCP connect
	TLSMs             int64  `json:"tls_ms"`     // dial segment: TLS handshake
	TLSResumed        bool   `json:"tls_resumed"`
	SetupMs           int64  `json:"setup_ms"` // setup write -> setupComplete, summed
	SetupBytes        int    `json:"setup_bytes"`
	ConnectAttempts   int    `json:"connect_attempts"`
	SetupCompleteMs   int64  `json:"setup_complete_ms"`
	AckSendMs         int64  `json:"ack_send_ms"`
	AckAudioMs        int64  `json:"ack_audio_ms"`
	AckDoneMs         int64  `json:"ack_done_ms"` // ack turn complete; mic hold releases here
	MicOpenMs         int64  `json:"mic_open_ms"` // mic truly open: pre-roll flushed / first live frame sent
	BufferedMs        int64  `json:"buffered_ms"` // pre-roll audio held during connect (+ack)
	BufferedFrames    int    `json:"buffered_frames"`
	BufferedDropped   int    `json:"buffered_dropped"` // frames lost to the pre-roll cap
	PrerollFlushMs    int64  `json:"preroll_flush_ms"`
	FirstTranscriptMs int64  `json:"first_transcript_ms"`
	FirstAudioMs      int64  `json:"first_audio_ms"` // first answer chunk from the model
	PlaybackMs        int64  `json:"playback_ms"`    // that chunk written to pacat
}

func newSessionLatency(source string, origin time.Time) SessionLatency {
	return SessionLatency{
		Source:            source,
		StartedAt:         origin.Format("15:04:05"),
		PreconnectMs:      -1,
		ConnectMs:         -1,
		DialMs:            -1,
		SetupMs:           -1,
		SetupCompleteMs:   -1,
		AckSendMs:         -1,
		AckAudioMs:        -1,
		AckDoneMs:         -1,
		MicOpenMs:         -1,
		BufferedMs:        -1,
		PrerollFlushMs:    -1,
		FirstTranscriptMs: -1,
		FirstAudioMs:      -1,
		PlaybackMs:        -1,
	}
}

// latencyTrace is the in-flight measurement for one cold start.
// Guarded by Controller.mu, like the rest of session state. The
// summary line is emitted exactly once: when the first answer chunk
// reaches pacat, or when the session ends / fails to connect before
// that (the breakdown then shows how far it got).
type latencyTrace struct {
	id       uint64
	origin   time.Time
	session  *gemini.Session
	reported bool
}

func (t *latencyTrace) playbackTag() string {
	return fmt.Sprintf("latency-%d", t.id)
}

func (t *latencyTrace) since(at time.Time) int64 {
	return at.Sub(t.origin).Milliseconds()
}

// beginLatencyTraceLocked starts measuring a cold start. Caller
// holds c.mu and has established that no session exists yet; an
// already-connected start must not overwrite the last breakdown.
func (c *Controller) beginLatencyTraceLocked(source string, origin time.Time) *latencyTrace {
	c.latencySeq++
	tr := &latencyTrace{id: c.latencySeq, origin: origin}
	c.latencyTrace = tr
	c.lastLatency = newSessionLatency(source, origin)
	return tr
}

// activeLatencyTraceLocked returns the in-flight trace if it belongs
// to the current session. Callbacks from a previous session (or a
// trace whose summary already went out) must not contaminate it.
func (c *Controller) activeLatencyTraceLocked() *latencyTrace {
	tr := c.latencyTrace
	if tr == nil || tr.reported {
		return nil
	}
	if tr.session != nil && tr.session != c.session {
		return nil
	}
	return tr
}

// finishLatencyTraceLocked emits the one summary line for a trace.
// Caller holds c.mu; the log call is the only work done under it.
func (c *Controller) finishLatencyTraceLocked(tr *latencyTrace, incomplete string) {
	if tr == nil || tr.reported {
		return
	}
	tr.reported = true
	if c.latencyTrace == tr {
		c.latencyTrace = nil
	}
	log.Printf("session latency %s", formatSessionLatency(c.lastLatency, incomplete))
}

func formatSessionLatency(l SessionLatency, incomplete string) string {
	ms := func(v int64) string {
		if v < 0 {
			return "n/a"
		}
		return fmt.Sprintf("%dms", v)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "source=%s preconnect=%s connect=%s dial=%s setup=%s setup_bytes=%d attempts=%d setup_complete=%s ack_send=%s ack_audio=%s ack_done=%s mic_open=%s buffered=%s/%df dropped=%d preroll_flush=%s transcript=%s first_audio=%s playback=%s",
		l.Source, ms(l.PreconnectMs), ms(l.ConnectMs), ms(l.DialMs), ms(l.SetupMs),
		l.SetupBytes, l.ConnectAttempts, ms(l.SetupCompleteMs), ms(l.AckSendMs),
		ms(l.AckAudioMs), ms(l.AckDoneMs), ms(l.MicOpenMs), ms(l.BufferedMs),
		l.BufferedFrames, l.BufferedDropped, ms(l.PrerollFlushMs), ms(l.FirstTranscriptMs),
		ms(l.FirstAudioMs), ms(l.PlaybackMs))
	if incomplete != "" {
		fmt.Fprintf(&b, " incomplete=%s", incomplete)
	}
	return b.String()
}

// onPlaybackTaggedWrite is audio.Playback's callback for the tagged
// first answer chunk: the moment it is written to pacat, which is
// playback start modulo PulseAudio's configured 40 ms latency.
func (c *Controller) onPlaybackTaggedWrite(tag string, writtenAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tr := c.activeLatencyTraceLocked()
	if tr == nil || tr.playbackTag() != tag {
		return
	}
	c.lastLatency.PlaybackMs = tr.since(writtenAt)
	c.lastLatency.Complete = true
	c.finishLatencyTraceLocked(tr, "")
}
