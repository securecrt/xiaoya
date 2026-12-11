package audio

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"xiaoya-ai/internal/executil"
)

const PlaybackSampleRate = 24000

type ChimeKind string

const (
	ChimeStart ChimeKind = "start"
	ChimeStop  ChimeKind = "stop"
	ChimeMute  ChimeKind = "mute"
	ChimeBTOn  ChimeKind = "bt_on"
	ChimeBTOff ChimeKind = "bt_off"
	ChimeError ChimeKind = "error"
)

// Playback streams 24kHz S16_LE mono PCM to the playback sink (pacat
// on stock firmware, aplay on the mainline rootfs — see ResolveSink),
// keeping it idle-suspended when not speaking and killing immediately on Flush().
// queueItem is one queued PCM chunk. tag is empty for ordinary
// audio; a tagged chunk reports back through OnTaggedWrite once it
// has actually been written to the sink (latency instrumentation uses
// this to tell queueing apart from playback start).
type queueItem struct {
	pcm []byte
	tag string
}

type Playback struct {
	// OnTaggedWrite, when set, is called from the playback loop
	// after a tagged chunk is written to the sink's stdin. It must be
	// fast: it runs between chunk writes.
	OnTaggedWrite func(tag string, writtenAt time.Time)

	mu          sync.Mutex
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	queue       chan queueItem
	lastWriteAt time.Time
	playing     bool
	outputLevel float64
	stopCh      chan struct{}
	doneCh      chan struct{}
	once        sync.Once
}

func NewPlayback() *Playback {
	p := &Playback{
		queue:  make(chan queueItem, 256),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	return p
}

func (p *Playback) Start() {
	go p.loop()
}

func (p *Playback) Stop() {
	p.once.Do(func() {
		close(p.stopCh)
	})
	p.Flush()
	<-p.doneCh
}

// WritePCM queues 24kHz S16_LE mono PCM audio for playback.
func (p *Playback) WritePCM(pcm []byte) {
	p.writePCM(pcm, "")
}

// WritePCMTagged is WritePCM with a tag reported through
// OnTaggedWrite when the chunk reaches the sink.
func (p *Playback) WritePCMTagged(pcm []byte, tag string) {
	p.writePCM(pcm, tag)
}

func (p *Playback) writePCM(pcm []byte, tag string) {
	if len(pcm) == 0 {
		return
	}
	cp := make([]byte, len(pcm))
	copy(cp, pcm)

	p.mu.Lock()
	p.lastWriteAt = time.Now()
	p.playing = true
	p.outputLevel = computePCMLevel(cp)
	p.mu.Unlock()

	item := queueItem{pcm: cp, tag: tag}
	select {
	case p.queue <- item:
	case <-p.stopCh:
	default:
		// Drop oldest packet if severely backlogged to preserve realtime feel.
		select {
		case <-p.queue:
		default:
		}
		select {
		case p.queue <- item:
		default:
		}
	}
}

// Flush immediately stops active audio output and empties the queue (for barge-in).
func (p *Playback) Flush() {
	for {
		select {
		case <-p.queue:
		default:
			goto drained
		}
	}
drained:
	p.mu.Lock()
	cmd := p.cmd
	stdin := p.stdin
	p.cmd = nil
	p.stdin = nil
	p.playing = false
	p.outputLevel = 0
	p.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
}

// IsPlaying reports whether audio playback is currently active (with a short tail).
func (p *Playback) IsPlaying() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.playing {
		return false
	}
	if time.Since(p.lastWriteAt) > 650*time.Millisecond && len(p.queue) == 0 {
		p.playing = false
		p.outputLevel = 0
		return false
	}
	return true
}

// OutputLevel returns the normalized RMS level (0..1) of the latest playback chunk.
func (p *Playback) OutputLevel() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.playing || time.Since(p.lastWriteAt) > 350*time.Millisecond {
		return 0
	}
	return p.outputLevel
}

// PlayChime synthesizes and plays a brief, soft status chime.
func (p *Playback) PlayChime(kind ChimeKind) {
	var pcm []byte
	switch kind {
	case ChimeStart:
		pcm = append(synthTone(587.33, 90, 0.12), synthTone(880.00, 120, 0.14)...)
	case ChimeStop:
		pcm = append(synthTone(659.25, 80, 0.10), synthTone(440.00, 110, 0.10)...)
	case ChimeMute:
		pcm = synthTone(330.00, 130, 0.12)
	case ChimeBTOn:
		pcm = append(synthTone(523.25, 80, 0.12), synthTone(659.25, 80, 0.12)...)
		pcm = append(pcm, synthTone(783.99, 130, 0.14)...)
	case ChimeBTOff:
		pcm = append(synthTone(783.99, 80, 0.10), synthTone(523.25, 130, 0.10)...)
	case ChimeError:
		// Low descending pair: unmistakably not the ready beep.
		pcm = append(synthTone(392.00, 130, 0.14), synthTone(261.63, 200, 0.14)...)
	default:
		return
	}
	p.WritePCM(pcm)
}

func (p *Playback) loop() {
	defer close(p.doneCh)
	idleTicker := time.NewTicker(500 * time.Millisecond)
	defer idleTicker.Stop()

	for {
		select {
		case <-p.stopCh:
			p.closeProcess()
			return
		case item := <-p.queue:
			if err := p.writeToSink(item.pcm); err != nil {
				p.closeProcess()
			} else if item.tag != "" && p.OnTaggedWrite != nil {
				p.OnTaggedWrite(item.tag, time.Now())
			}
		case <-idleTicker.C:
			p.mu.Lock()
			idle := p.cmd != nil && time.Since(p.lastWriteAt) > 2500*time.Millisecond && len(p.queue) == 0
			if idle {
				p.playing = false
				p.outputLevel = 0
			}
			p.mu.Unlock()
			if idle {
				p.closeProcess()
			}
		}
	}
}

func (p *Playback) ensureProcess() (io.WriteCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stdin != nil && p.cmd != nil {
		return p.stdin, nil
	}
	// Mainline: the AEC loopback capture locks the TDM clock at
	// 48 kHz, so a 24 kHz playback open fails EINVAL while
	// wake-demo holds the reference. The aplay sink therefore
	// runs at 48 kHz and writeToSink upsamples 24k->48k.
	rate := PlaybackSampleRate
	if ResolveSink() == SinkAplay {
		rate = PlaybackSampleRate * 2
	}
	cmd := SinkCommand(context.Background(), SinkSpec{Rate: rate, Channels: 1, LatencyMs: 40, ProcessMs: 20})
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	p.cmd = cmd
	p.stdin = stdin
	return stdin, nil
}

func (p *Playback) writeToSink(chunk []byte) error {
	stdin, err := p.ensureProcess()
	if err != nil {
		return err
	}
	if ResolveSink() == SinkAplay {
		chunk = upsample2x(chunk)
	}
	_, err = stdin.Write(chunk)
	return err
}

// upsample2x linearly interpolates s16le mono 24 kHz -> 48 kHz.
// TTS bandwidth makes linear interpolation inaudible here.
func upsample2x(pcm []byte) []byte {
	n := len(pcm) / 2
	if n == 0 {
		return pcm
	}
	out := make([]byte, n*4)
	prev := int32(int16(binary.LittleEndian.Uint16(pcm)))
	for i := 0; i < n; i++ {
		cur := int32(int16(binary.LittleEndian.Uint16(pcm[i*2:])))
		binary.LittleEndian.PutUint16(out[i*4:], uint16(int16((prev+cur)/2)))
		binary.LittleEndian.PutUint16(out[i*4+2:], uint16(int16(cur)))
		prev = cur
	}
	return out
}

func (p *Playback) closeProcess() {
	p.mu.Lock()
	cmd := p.cmd
	stdin := p.stdin
	p.cmd = nil
	p.stdin = nil
	p.playing = false
	p.outputLevel = 0
	p.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil {
		_ = cmd.Wait()
	}
}

func computePCMLevel(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sumSq float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768.0
		sumSq += s * s
	}
	rms := math.Sqrt(sumSq / float64(n))
	level := rms * 3.5
	if level > 1 {
		level = 1
	}
	return level
}

func synthTone(freqHz float64, durationMs int, amp float64) []byte {
	n := PlaybackSampleRate * durationMs / 1000
	if n <= 0 {
		return nil
	}
	fadeSamples := PlaybackSampleRate * 12 / 1000
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		env := 1.0
		if i < fadeSamples {
			env = float64(i) / float64(fadeSamples)
		} else if i > n-fadeSamples {
			env = float64(n-i) / float64(fadeSamples)
		}
		v := math.Sin(2*math.Pi*freqHz*float64(i)/PlaybackSampleRate) * amp * env
		s := clampInt16(v * 32767.0)
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

func clampInt16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}

// PlayFile plays a local audio file via the playback sink (direct
// paplay/aplay for .wav, or ffmpeg -> sink for compressed formats
// such as .ogg/.mp3).
func PlayFile(path string) error {
	return PlayFileContext(context.Background(), path)
}

// PlayFileContext plays a local audio file via the sink and terminates
// playback immediately if ctx is canceled.
func PlayFileContext(ctx context.Context, path string) error {
	// aplay backend (mainline rootfs): wav files play directly, other
	// formats go through ffmpeg to wav on aplay stdin (aplay parses the
	// wav header itself). No paplay/PulseAudio involved.
	if ResolveSink() == SinkAplay {
		aplayPath := executil.Resolve("aplay")
		if strings.EqualFold(filepath.Ext(path), ".wav") {
			return exec.CommandContext(ctx, aplayPath, "-q", "-D", ALSADevice(), path).Run()
		}
		ffmpegPath := executil.Resolve("ffmpeg")
		ff := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-i", path, "-f", "wav", "-")
		pa := exec.CommandContext(ctx, aplayPath, "-q", "-D", ALSADevice())
		return pipeThrough(ctx, ff, pa)
	}
	paplayPath := executil.Resolve("paplay")
	if strings.EqualFold(filepath.Ext(path), ".wav") {
		return exec.CommandContext(ctx, paplayPath, path).Run()
	}
	ffmpegPath := executil.Resolve("ffmpeg")
	ff := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-i", path, "-f", "wav", "-")
	pa := exec.CommandContext(ctx, paplayPath)
	return pipeThrough(ctx, ff, pa)
}

// pipeThrough runs ff with its stdout feeding pa stdin, returning the
// first failure (pa first: a dead sink is the root cause).
func pipeThrough(ctx context.Context, ff, pa *exec.Cmd) error {
	pipe, err := ff.StdoutPipe()
	if err != nil {
		return err
	}
	pa.Stdin = pipe
	if err := pa.Start(); err != nil {
		return err
	}
	if err := ff.Start(); err != nil {
		_ = pa.Process.Kill()
		_ = pa.Wait()
		return err
	}
	ffErr := ff.Wait()
	paErr := pa.Wait()
	if paErr != nil {
		return paErr
	}
	return ffErr
}
