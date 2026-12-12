package music

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/go-mp3"

	"xiaoya-ai/internal/audio"
)

// StreamPlayer plays whole tracks from memory. sodam-svc owns the
// queue and serves each track as one MP3 file (/track.mp3, 48 kHz
// stereo); the player downloads the current track (3-4 MB, about a
// second on the LAN), decodes it locally to the playback sink
// (aplay hw:0,2 on the mainline rootfs — see audio.ResolveSink),
// prefetches the next track while playing, and drops the bytes
// when the queue moves on. The old design pulled a real-time
// 1.5 Mbps PCM stream, so every Wi-Fi stall (seconds long on this
// chip) was an audible stutter; a whole file in RAM cannot stall.
// Keeping this separate from audio.Playback (24kHz mono Gemini
// TTS) lets music and voice playback stay decoupled.
type StreamPlayer struct {
	// lifecycleMu serializes whole Start/Stop transitions (including
	// waiting for the previous stream goroutine to exit) so concurrent
	// callers cannot interleave cancel/wait/replace steps and leak a
	// stream or resurrect a stopped one. mu only guards the fields.
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	active      bool
	startedAt   time.Time
	baseURL     string
	cancel      context.CancelFunc
	doneCh      chan struct{}
	hardware    bool
	// cache holds whole-track MP3 bytes by track id: current plus
	// prefetched next, nothing more. It survives Stop so a
	// conversation pause/resume does not re-download; entries are
	// pruned to the live queue window on every download.
	cacheMu       sync.Mutex
	downloadMu    sync.Mutex
	cache         map[string][]byte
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

// Start begins following sodam-svc playback state at baseURL and
// playing whole tracks from memory. Calling Start when already
// active on the same URL is a no-op.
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

// statusPollInterval bounds how quickly pause/seek/track changes
// on sodam-svc reach the local player. The status document is
// small; even on the stall-prone Wi-Fi this is negligible load.
const statusPollInterval = 700 * time.Millisecond

// seekJumpSeconds is the position discontinuity (service position
// vs locally expected position) treated as a user seek rather
// than clock drift between the two players.
const seekJumpSeconds = 2.5

func (p *StreamPlayer) run(ctx context.Context, baseURL string, done chan struct{}) {
	defer close(done)
	client := NewClient(baseURL)
	for ctx.Err() == nil {
		st, err := client.Status(ctx)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("music: status poll failed: %v", err)
				sleepCtx(ctx, time.Second)
			}
			continue
		}
		if st.Track == nil || (st.State != "playing" && st.State != "loading") {
			sleepCtx(ctx, statusPollInterval)
			continue
		}
		outcome := p.playTrack(ctx, client, st)
		switch outcome {
		case playFinished:
			// Local EOF: tell sodam-svc to advance the queue,
			// then wait for the track/state to change instead
			// of replaying the same track.
			reportCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := client.ReportFinished(reportCtx, st.QueueGen, st.Track.ID); err != nil {
				log.Printf("music: report finished %s: %v", st.Track.ID, err)
			}
			cancel()
			p.waitTrackChange(ctx, client, st.Track.ID)
		case playInterrupted:
			// Pause/seek/track change: outer loop re-reads
			// status and does the right thing.
		case playFailed:
			sleepCtx(ctx, time.Second)
		}
	}
}

type playOutcome int

const (
	playFinished playOutcome = iota
	playInterrupted
	playFailed
)

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (p *StreamPlayer) waitTrackChange(ctx context.Context, client *Client, trackID string) {
	for ctx.Err() == nil {
		st, err := client.Status(ctx)
		if err == nil && (st.Track == nil || st.Track.ID != trackID ||
			(st.State != "playing" && st.State != "loading")) {
			return
		}
		sleepCtx(ctx, statusPollInterval)
	}
}

// trackBytes returns the whole MP3 for id, downloading it into
// memory on a cache miss. keep lists the track ids worth
// retaining (current + next); everything else is dropped.
func (p *StreamPlayer) trackBytes(ctx context.Context, client *Client, id string, keep map[string]bool) ([]byte, error) {
	p.cacheMu.Lock()
	if p.cache == nil {
		p.cache = make(map[string][]byte)
	}
	for cachedID := range p.cache {
		if !keep[cachedID] {
			delete(p.cache, cachedID)
		}
	}
	data, ok := p.cache[id]
	p.cacheMu.Unlock()
	if ok {
		return data, nil
	}
	// Serialize downloads: a prefetch and the track transition
	// must not pull the same file twice over the weak Wi-Fi.
	p.downloadMu.Lock()
	defer p.downloadMu.Unlock()
	p.cacheMu.Lock()
	data, ok = p.cache[id]
	p.cacheMu.Unlock()
	if ok {
		return data, nil
	}
	dlCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	started := time.Now()
	data, err := client.DownloadTrackMP3(dlCtx, id)
	if err != nil {
		return nil, err
	}
	log.Printf("music: downloaded track %s: %d bytes in %s", id, len(data),
		time.Since(started).Round(time.Millisecond))
	p.cacheMu.Lock()
	p.cache[id] = data
	p.cacheMu.Unlock()
	return data, nil
}

// prefetchNext downloads the queue's next track into memory while
// the current one plays, so the transition needs no network.
func (p *StreamPlayer) prefetchNext(ctx context.Context, client *Client, st Status) {
	next := st.QueueIndex + 1
	if next < 0 || next >= len(st.Queue) {
		return
	}
	nextID := st.Queue[next].ID
	keep := map[string]bool{st.Track.ID: true, nextID: true}
	go func() {
		if _, err := p.trackBytes(ctx, client, nextID, keep); err != nil && ctx.Err() == nil {
			log.Printf("music: prefetch %s failed: %v", nextID, err)
		}
	}()
}

func (p *StreamPlayer) playTrack(ctx context.Context, client *Client, st Status) playOutcome {
	trackID := st.Track.ID
	keep := map[string]bool{trackID: true}
	if next := st.QueueIndex + 1; next >= 0 && next < len(st.Queue) {
		keep[st.Queue[next].ID] = true
	}
	data, err := p.trackBytes(ctx, client, trackID, keep)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("music: download %s failed: %v", trackID, err)
		}
		return playFailed
	}
	// Re-read status after the download: the service clock kept
	// running (or the user paused/skipped) while bytes crossed.
	if fresh, err := client.Status(ctx); err == nil {
		st = fresh
		if st.Track == nil || st.Track.ID != trackID ||
			(st.State != "playing" && st.State != "loading") {
			return playInterrupted
		}
	}
	p.prefetchNext(ctx, client, st)

	dec, err := mp3.NewDecoder(bytes.NewReader(data))
	if err != nil {
		log.Printf("music: mp3 decode %s: %v", trackID, err)
		return playFailed
	}
	if dec.SampleRate() != 48000 {
		log.Printf("music: track %s sample rate %d, want 48000", trackID, dec.SampleRate())
		return playFailed
	}
	startPos := st.PositionSeconds
	if startPos > 0 {
		offset := int64(startPos*48000) * 4
		if _, err := dec.Seek(offset, io.SeekStart); err != nil {
			log.Printf("music: seek %s to %.1fs: %v", trackID, startPos, err)
			return playFailed
		}
	}

	sinkCtx, cancelSink := context.WithCancel(ctx)
	defer cancelSink()
	cmd := audio.SinkCommand(sinkCtx, audio.SinkSpec{Rate: 48000, Channels: 2, LatencyMs: 120})
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return playFailed
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		log.Printf("music: start sink: %v", err)
		return playFailed
	}
	defer func() {
		_ = stdin.Close()
		cancelSink()
		_ = cmd.Wait()
	}()

	// Monitor service state while decoding: pause, stop, track
	// change and seeks all interrupt local playback; the outer
	// loop then reconciles from fresh status.
	interrupt := make(chan struct{}, 1)
	monitorDone := make(chan struct{})
	var framesWritten int64
	var framesMu sync.Mutex
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(statusPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sinkCtx.Done():
				return
			case <-ticker.C:
			}
			fresh, err := client.Status(sinkCtx)
			if err != nil {
				continue // Wi-Fi stall: local playback carries on
			}
			framesMu.Lock()
			expected := startPos + float64(framesWritten)/48000.0
			framesMu.Unlock()
			// Keep service status in step with the local clock.
			reportCtx, cancel := context.WithTimeout(sinkCtx, 2*time.Second)
			_ = client.ReportPosition(reportCtx, st.QueueGen, trackID, expected)
			cancel()
			if fresh.Track == nil || fresh.Track.ID != trackID ||
				(fresh.State != "playing" && fresh.State != "loading") ||
				fresh.PlaybackSeq != st.PlaybackSeq ||
				math.Abs(fresh.PositionSeconds-expected) > seekJumpSeconds {
				select {
				case interrupt <- struct{}{}:
				default:
				}
				return
			}
		}
	}()
	defer func() {
		cancelSink()
		<-monitorDone
	}()

	var analyzer spectrumAnalyzer
	buf := make([]byte, 16384)
	for {
		select {
		case <-ctx.Done():
			return playInterrupted
		case <-interrupt:
			return playInterrupted
		default:
		}
		n, rerr := dec.Read(buf)
		if n > 0 {
			if _, werr := stdin.Write(buf[:n]); werr != nil {
				if ctx.Err() != nil {
					return playInterrupted
				}
				log.Printf("music: sink write: %v", werr)
				return playFailed
			}
			framesMu.Lock()
			framesWritten += int64(n / 4)
			framesMu.Unlock()
			p.mu.Lock()
			specCb := p.onSpectrum
			p.mu.Unlock()
			if specCb != nil {
				specCb(analyzer.analyzePCM48kStereo(buf[:n]))
			}
		}
		if rerr == io.EOF {
			return playFinished
		}
		if rerr != nil {
			log.Printf("music: decode %s: %v", trackID, rerr)
			return playFailed
		}
	}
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
