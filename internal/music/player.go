package music

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"xiaoya-ai/internal/audio"
)

// StreamPlayer pulls the 48kHz stereo S16_LE PCM stream from sodam-svc's
// /stream.pcm endpoint and pipes it to a dedicated playback sink process
// (pacat on stock firmware, aplay hw:0,2 on the mainline rootfs — see
// audio.ResolveSink). The stream is already PCM: zero decoding on-device.
// Keeping this separate from audio.Playback (24kHz mono Gemini TTS) lets music
// and voice playback stay completely decoupled.
type StreamPlayer struct {
	// lifecycleMu serializes whole Start/Stop transitions (including
	// waiting for the previous stream goroutine to exit) so concurrent
	// callers cannot interleave cancel/wait/replace steps and leak a
	// stream or resurrect a stopped one. mu only guards the fields.
	lifecycleMu   sync.Mutex
	mu            sync.Mutex
	active        bool
	startedAt     time.Time
	baseURL       string
	cancel        context.CancelFunc
	doneCh        chan struct{}
	hardware      bool
	onSpectrum    func([6]float64)
	onStateChange func(bool)
}

func NewStreamPlayer(hardwareEnabled bool) *StreamPlayer {
	return &StreamPlayer{hardware: hardwareEnabled}
}

// SetCallbacks registers optional callbacks for real-time 6-band spectrum
// frames and active-state transitions (used to drive the LED ring equalizer).
func (p *StreamPlayer) SetCallbacks(onSpectrum func([6]float64), onStateChange func(bool)) {
	p.mu.Lock()
	p.onSpectrum = onSpectrum
	p.onStateChange = onStateChange
	p.mu.Unlock()
}

// Start begins streaming from baseURL/stream.pcm. Calling Start when already
// streaming from the same URL is a no-op.
func (p *StreamPlayer) Start(baseURL string) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" || !p.hardware {
		return
	}
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.mu.Lock()
	if p.active && p.baseURL == u {
		p.mu.Unlock()
		return
	}
	prevCancel := p.cancel
	prevDone := p.doneCh
	p.active = false
	p.cancel = nil
	p.doneCh = nil
	p.mu.Unlock()

	if prevCancel != nil {
		prevCancel()
		if prevDone != nil {
			<-prevDone
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.mu.Lock()
	p.active = true
	p.startedAt = time.Now()
	p.baseURL = u
	p.cancel = cancel
	p.doneCh = done
	cb := p.onStateChange
	p.mu.Unlock()

	if cb != nil {
		cb(true)
	}
	go p.run(ctx, u, done)
}

// Stop terminates the HTTP stream and kills the sink immediately.
func (p *StreamPlayer) Stop() {
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.mu.Lock()
	wasActive := p.active
	cancel := p.cancel
	done := p.doneCh
	p.active = false
	p.cancel = nil
	p.doneCh = nil
	specCb := p.onSpectrum
	stateCb := p.onStateChange
	p.mu.Unlock()

	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	}
	if specCb != nil {
		specCb([6]float64{})
	}
	if wasActive && stateCb != nil {
		stateCb(false)
	}
}

func (p *StreamPlayer) IsActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

func (p *StreamPlayer) StartedAt() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.startedAt
}

func (p *StreamPlayer) run(ctx context.Context, baseURL string, done chan struct{}) {
	defer close(done)
	streamURL := baseURL + "/stream.pcm"
	// No http.Client.Timeout: the PCM stream is indefinite. Bound the
	// connect and response-header phases instead; streamOnce bounds
	// stalls between body reads.
	client := &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}}

	for {
		if ctx.Err() != nil {
			return
		}
		if err := p.streamOnce(ctx, client, streamURL); err != nil && ctx.Err() == nil {
			log.Printf("music stream error (%s): %v", streamURL, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}

// streamReadTimeout bounds a stall between PCM chunks: a healthy
// stream delivers continuously (silence included), so no data for
// this long means the connection is wedged and run should reconnect.
const streamReadTimeout = 15 * time.Second

func (p *StreamPlayer) streamOnce(ctx context.Context, client *http.Client, streamURL string) error {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, streamURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("music stream: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	cmd := audio.SinkCommand(ctx, audio.SinkSpec{Rate: 48000, Channels: 2, LatencyMs: 120})
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}

	// Read on a goroutine so a stalled body can time out instead of
	// blocking forever; cancelling reqCtx unblocks the pending Read.
	type readResult struct {
		data []byte
		err  error
	}
	reads := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 8192)
		for {
			n, rerr := resp.Body.Read(buf)
			var chunk []byte
			if n > 0 {
				chunk = append(chunk, buf[:n]...)
			}
			select {
			case reads <- readResult{data: chunk, err: rerr}:
			case <-reqCtx.Done():
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	var analyzer spectrumAnalyzer
	var copyErr error
	stall := time.NewTimer(streamReadTimeout)
loop:
	for {
		if !stall.Stop() {
			select {
			case <-stall.C:
			default:
			}
		}
		stall.Reset(streamReadTimeout)
		select {
		case <-ctx.Done():
			break loop
		case <-stall.C:
			copyErr = fmt.Errorf("music stream: no data for %s", streamReadTimeout)
			break loop
		case r := <-reads:
			if len(r.data) > 0 {
				if _, werr := stdin.Write(r.data); werr != nil {
					copyErr = werr
					break loop
				}
				p.mu.Lock()
				specCb := p.onSpectrum
				p.mu.Unlock()
				if specCb != nil {
					specCb(analyzer.analyzePCM48kStereo(r.data))
				}
			}
			if r.err != nil {
				if r.err != io.EOF {
					copyErr = r.err
				}
				break loop
			}
		}
	}
	stall.Stop()
	cancel() // unblock the reader goroutine
	_ = stdin.Close()
	if waitErr := cmd.Wait(); copyErr == nil && ctx.Err() == nil && waitErr != nil {
		copyErr = fmt.Errorf("music sink: %w", waitErr)
	}
	return copyErr
}

// spectrumAnalyzer computes 6 real-time frequency bands (bass -> treble) from
// 48kHz stereo S16_LE PCM chunks using lightweight Goertzel filters + adaptive
// peak tracking.
type spectrumAnalyzer struct {
	smooth [6]float64
	peak   [6]float64
}

// 6 target frequencies (Hz) analyzed at 8kHz decimated mono (6x decimation from 48kHz).
var eqFreqs = [6]float64{90, 220, 520, 1100, 2200, 3400}

func (a *spectrumAnalyzer) analyzePCM48kStereo(pcm []byte) [6]float64 {
	// 1 stereo frame = 4 bytes (L int16 + R int16). Decimate by 6 -> 8kHz mono.
	const decimate = 6
	const sampleRate = 8000.0
	const maxSamples = 128

	var samples [maxSamples]float64
	count := 0
	for off := 0; off+3 < len(pcm) && count < maxSamples; off += 4 * decimate {
		l := int16(binary.LittleEndian.Uint16(pcm[off : off+2]))
		r := int16(binary.LittleEndian.Uint16(pcm[off+2 : off+4]))
		samples[count] = (float64(l) + float64(r)) / 65536.0
		count++
	}
	if count < 16 {
		return a.smooth
	}

	var out [6]float64
	invN := 1.0 / float64(count)
	for b, freq := range eqFreqs {
		omega := 2.0 * math.Pi * freq / sampleRate
		coeff := 2.0 * math.Cos(omega)
		var s0, s1, s2 float64
		for i := 0; i < count; i++ {
			// Simple Hann-like windowing isn't needed for LED visuals; raw Goertzel is crisp and fast.
			s0 = samples[i] + coeff*s1 - s2
			s2 = s1
			s1 = s0
		}
		power := s1*s1 + s2*s2 - coeff*s1*s2
		if power < 0 {
			power = 0
		}
		mag := math.Sqrt(power) * invN

		// Adaptive per-band peak tracker so quiet and loud songs both dance vividly.
		if a.peak[b] < 0.015 {
			a.peak[b] = 0.015
		}
		if mag > a.peak[b] {
			a.peak[b] = mag
		} else {
			a.peak[b] = a.peak[b]*0.985 + 0.015*0.015
		}

		norm := mag / a.peak[b]
		if norm > 1 {
			norm = 1
		}
		// Fast attack, smooth decay.
		if norm > a.smooth[b] {
			a.smooth[b] = a.smooth[b]*0.30 + norm*0.70
		} else {
			a.smooth[b] = a.smooth[b]*0.72 + norm*0.28
		}
		out[b] = a.smooth[b]
	}
	return out
}
