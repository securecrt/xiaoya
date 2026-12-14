package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"xiaoya-ai/internal/tts"
)

// TTSOptions controls one verbatim text-to-speech announcement.
type TTSOptions struct {
	Text           string  `json:"text"`
	Voice          string  `json:"voice,omitempty"`
	Speed          float64 `json:"speed,omitempty"`
	Volume         int     `json:"volume,omitempty"` // 0 = keep current; 1..100 = percent; 120..220 = raw
	InterruptSleep bool    `json:"interrupt_sleep,omitempty"`
}

// normalizeVolumeArg accepts either 0..100 percent (mapped into
// volumeMin..volumeMax) or direct hardware raw values (120..220).
func normalizeVolumeArg(v int) (int, bool) {
	if v <= 0 {
		return 0, false
	}
	if v <= 100 {
		raw := volumeMin + (v*(volumeMax-volumeMin)+50)/100
		return clampVolume(raw), true
	}
	return clampVolume(v), true
}

// SpeakTTS synthesizes text via the configured self-hosted OpenAI-compatible
// TTS server and plays it through the speaker's shared 24kHz PCM pipeline.
//
// Arbitration guarantees:
//   - Respects night low-power sleep unless InterruptSleep is true; never
//     wakes the microphone when announcing an urgent message during sleep.
//   - Rejects cleanly if a live Gemini conversation is active.
//   - Pauses active music playback before speaking and resumes it after audio
//     has finished draining.
//   - Temporarily applies Volume (if specified) and restores the previous
//     volume on return.
func (c *Controller) SpeakTTS(ctx context.Context, opts TTSOptions) error {
	text := strings.TrimSpace(opts.Text)
	if text == "" {
		return errors.New("tts: text is required")
	}
	cfg := c.cfgMgr.Get().TTS
	if !cfg.Enabled {
		return errors.New("tts: disabled in config (enable in Web UI under TTS settings)")
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return errors.New("tts: base_url is not configured")
	}

	c.ttsMu.Lock()
	defer c.ttsMu.Unlock()

	c.mu.Lock()
	if c.session != nil || c.state == StateConnecting || c.state == StateListening || c.state == StateSpeaking {
		c.mu.Unlock()
		return errors.New("speaker is busy in an active conversation")
	}
	if c.nightSleeping && !opts.InterruptSleep {
		c.mu.Unlock()
		return errors.New("speaker is in night low-power sleep (pass interrupt_sleep=true to override)")
	}
	prevVol := c.volume
	c.mu.Unlock()

	// Pause music cleanly if currently playing, and resume after TTS drains.
	resumedMusic := false
	if c.musicPlayer != nil && c.musicPlayer.IsPlaying() {
		if err := c.MusicPause(ctx); err == nil {
			resumedMusic = true
		}
	}
	defer func() {
		if resumedMusic {
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.MusicResume(rctx); err != nil {
				log.Printf("tts: resume music after announcement: %v", err)
			}
		}
	}()

	// Optional temporary volume override.
	volChanged := false
	if rawVol, ok := normalizeVolumeArg(opts.Volume); ok && rawVol != prevVol {
		if _, err := c.SetVolume(rawVol, false); err == nil {
			volChanged = true
		}
	}
	defer func() {
		if volChanged {
			_, _ = c.SetVolume(prevVol, false)
		}
	}()

	voice := strings.TrimSpace(opts.Voice)
	if voice == "" {
		voice = cfg.Voice
	}
	speed := opts.Speed
	if speed <= 0 {
		speed = cfg.Speed
	}

	client := c.ttsClient
	if client == nil {
		client = tts.NewClient()
	}

	started := time.Now()
	var streamStart time.Time
	totalBytes := 0
	const (
		bytesPerSec = tts.TargetSampleRate * 2 // 48,000 B/s @ 24kHz S16_LE mono
		prebufDur   = 1500 * time.Millisecond  // 1.5s burst headroom inside playback.queue
	)
	err := client.SynthesizeStream(ctx, tts.Request{
		BaseURL: cfg.BaseURL,
		APIKey:  cfg.APIKey,
		Model:   cfg.Model,
		Voice:   voice,
		Format:  cfg.Format,
		Speed:   speed,
		Text:    text,
	}, func(pcm24k []byte) error {
		if streamStart.IsZero() {
			streamStart = time.Now()
		}
		// Pace faster-than-realtime synthesis against playback wall time so
		// long TTS passages never overflow playback.queue and drop audio.
		audioDur := time.Duration(totalBytes) * time.Second / bytesPerSec
		if wait := audioDur - time.Since(streamStart) - prebufDur; wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		totalBytes += len(pcm24k)
		c.playback.WritePCM(pcm24k)
		return nil
	})
	if err != nil {
		return fmt.Errorf("tts speak: %w", err)
	}

	// Wait for the audio sink to finish draining before restoring volume/music.
	drainDeadline := time.Now().Add(30 * time.Second)
	for c.playback.IsPlaying() && time.Now().Before(drainDeadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
	}
	log.Printf("tts: spoke %q (voice=%s bytes=%d dur=%dms)", text, voice, totalBytes, time.Since(started).Milliseconds())
	return nil
}
