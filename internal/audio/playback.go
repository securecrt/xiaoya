package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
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
// this to tell queueing apart from playback start). gen is the
// Flush generation the chunk was queued in; a chunk whose gen no
// longer matches Playback.gen was flushed before it played and
// must be dropped, never written to a fresh sink process.
type queueItem struct {
	pcm []byte
	tag string
	gen uint64
	// drain, when non-nil, marks a Drain barrier: the loop closes
	// it after every chunk queued before it has been written and
	// the sink process has exited (stdin EOF drains the device
	// buffer), i.e. the audio has actually finished playing.
	drain chan struct{}
}

// errStaleChunk marks a chunk invalidated by Flush before the loop
// wrote it. It is not a sink failure: the loop must not tear down
// whatever (newer) process is current when it sees one.
var errStaleChunk = errors.New("audio: chunk flushed before playback")

// stderrTail is a bounded, goroutine-safe tail of sink stderr.
type stderrTail struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *stderrTail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(b)
	if t.buf.Len() > 4096 {
		tail := append([]byte(nil), t.buf.Bytes()[t.buf.Len()-4096:]...)
		t.buf.Reset()
		t.buf.Write(tail)
	}
	return len(b), nil
}

func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(t.buf.String())
}

type Playback struct {
	// OnTaggedWrite, when set, is called from the playback loop
	// after a tagged chunk is written to the sink's stdin. It must be
	// fast: it runs between chunk writes.
	OnTaggedWrite func(tag string, writtenAt time.Time)

	mu    sync.Mutex
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// sinkDone receives the sink process exit (Wait runs in its
	// own goroutine from open); sinkStderr tails its stderr so a
	// busy-device death is diagnosable instead of silent.
	// sinkChecked marks a sink that survived the open grace
	// period (see writeToSink).
	sinkDone    chan error
	sinkStderr  *stderrTail
	sinkChecked bool
	queue       chan queueItem
	lastWriteAt time.Time
	playing     bool
	outputLevel float64
	stopCh      chan struct{}
	doneCh      chan struct{}
	// gen is bumped by every Flush; see queueItem.gen.
	gen uint64
	// started/stopped make Start/Stop idempotent and order-safe:
	// a Playback is single-use (no restart after Stop).
	started bool
	stopped bool
}

func NewPlayback() *Playback {
	p := &Playback{
		queue:  make(chan queueItem, 256),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	return p
}

// Start launches the playback loop. It is a no-op when already
// started or after Stop.
func (p *Playback) Start() {
	p.mu.Lock()
	if p.started || p.stopped {
		p.mu.Unlock()
		return
	}
	p.started = true
	p.mu.Unlock()
	go p.loop()
}

// Stop shuts the loop down and kills any active sink process. It
// is safe to call more than once and before Start (a later Start
// is then a no-op, and Stop does not wait for a loop that will
// never run). It must not be called from OnTaggedWrite, which runs
// on the loop goroutine Stop waits for.
func (p *Playback) Stop() {
	p.mu.Lock()
	already := p.stopped
	p.stopped = true
	started := p.started
	p.mu.Unlock()
	if !already {
		close(p.stopCh)
	}
	p.Flush()
	if started {
		<-p.doneCh
	}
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
	if p.stopped {
		p.mu.Unlock()
		return
	}
	p.lastWriteAt = time.Now()
	p.playing = true
	p.outputLevel = computePCMLevel(cp)
	gen := p.gen
	p.mu.Unlock()

	item := queueItem{pcm: cp, tag: tag, gen: gen}
	select {
	case p.queue <- item:
	case <-p.stopCh:
	default:
		// Drop oldest packet if severely backlogged to preserve realtime feel.
		select {
		case dropped := <-p.queue:
			if dropped.drain != nil {
				close(dropped.drain)
			}
		default:
		}
		select {
		case p.queue <- item:
		default:
		}
	}
}

// Flush immediately stops active audio output and empties the
// queue (for barge-in). Draining alone is not enough: a chunk the
// loop already dequeued, or one a racing WritePCM enqueues after
// the drain, would otherwise be written to a fresh sink process
// after the kill and resurrect flushed audio. The generation bump
// (under mu, atomic against ensureProcess's check) invalidates
// every chunk queued up to now; chunks queued after Flush carry
// the new generation and play normally.
func (p *Playback) Flush() {
	for {
		select {
		case item := <-p.queue:
			if item.drain != nil {
				close(item.drain)
			}
		default:
			goto drained
		}
	}
drained:
	p.mu.Lock()
	p.gen++
	cmd := p.cmd
	stdin := p.stdin
	done := p.sinkDone
	p.cmd = nil
	p.stdin = nil
	p.sinkDone = nil
	p.sinkStderr = nil
	p.sinkChecked = false
	p.playing = false
	p.outputLevel = 0
	p.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		if done != nil {
			<-done
		}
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

// Drain blocks until every chunk queued before the call has
// actually finished playing: a barrier item rides the FIFO queue,
// and when the loop reaches it, it closes the sink stdin and waits
// for the sink process to exit, which only happens after the
// device buffer has drained. This is the handshake session close
// must use; IsPlaying is a heuristic (enqueue time plus a tail)
// and returns early while up to a pipe buffer of audio is still
// unplayed, truncating farewell speech. Returns false on timeout
// or when playback is stopped/flushed first (also unblocks).
func (p *Playback) Drain(timeout time.Duration) bool {
	p.mu.Lock()
	if p.stopped || !p.started {
		p.mu.Unlock()
		return true
	}
	gen := p.gen
	p.mu.Unlock()
	done := make(chan struct{})
	item := queueItem{gen: gen, drain: done}
	select {
	case p.queue <- item:
	case <-p.stopCh:
		return false
	case <-time.After(timeout):
		return false
	}
	select {
	case <-done:
		return true
	case <-p.stopCh:
		return false
	case <-time.After(timeout):
		return false
	}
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
			if item.drain != nil {
				// Barrier reached: everything before it is in the
				// sink. Closing stdin lets the sink drain the
				// device buffer and exit; that exit is the proof
				// playback finished. A stale barrier (flushed)
				// must not close a newer generation sink.
				p.mu.Lock()
				stale := item.gen != p.gen
				p.mu.Unlock()
				if !stale {
					p.closeProcess()
				}
				close(item.drain)
				continue
			}
			if err := p.writeToSink(item); err != nil {
				if !errors.Is(err, errStaleChunk) {
					p.closeProcess()
				}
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

func (p *Playback) ensureProcess(gen uint64) (io.WriteCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// The generation check runs under mu, atomic against Flush's
	// bump + process teardown: either this runs first and Flush
	// kills the process handed out here (the write then fails into
	// a dying pipe), or Flush ran first and the stale chunk never
	// reaches a sink at all.
	if gen != p.gen {
		return nil, errStaleChunk
	}
	if p.stdin != nil && p.cmd != nil {
		return p.stdin, nil
	}
	// Mainline: the AEC loopback capture locks the TDM clock at
	// 48 kHz, so a 24 kHz playback open fails EINVAL while
	// xiaoya-frontend holds the reference. The aplay sink therefore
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
	tail := &stderrTail{}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	p.cmd = cmd
	p.stdin = stdin
	p.sinkDone = done
	p.sinkStderr = tail
	p.sinkChecked = false
	return stdin, nil
}

// sinkRetryWindow bounds reopening a contended device for one
// chunk. The playback device is single-owner (music sink, a
// draining prior TTS sink); a holder that outlasts this window
// is a real failure and must surface in the log, not eat speech
// silently. Same arbitration the music pump already uses.
const sinkRetryWindow = 5 * time.Second

func (p *Playback) writeToSink(item queueItem) error {
	chunk := item.pcm
	if ResolveSink() == SinkAplay {
		chunk = upsample2x(chunk)
	}
	deadline := time.Now().Add(sinkRetryWindow)
	for {
		stdin, err := p.ensureProcess(item.gen)
		if err != nil {
			return err
		}
		if err := p.checkSinkOpen(item.gen); err != nil {
			if errors.Is(err, errStaleChunk) {
				return err
			}
			if time.Now().After(deadline) {
				return err
			}
			select {
			case <-p.stopCh:
				return err
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		if _, err := stdin.Write(chunk); err != nil {
			p.logSinkDeath("write", err)
			p.closeProcess()
			if time.Now().After(deadline) {
				return err
			}
			select {
			case <-p.stopCh:
				return err
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		return nil
	}
}

// checkSinkOpen gives a freshly opened sink a grace period to
// die on a busy device before the first write: its stdin pipe
// can absorb chunks into the pipe buffer, so a write succeeding
// proves nothing about sound coming out. A sink that exits in
// the grace period is torn down and reported so the caller
// reopens and retries the same chunk.
func (p *Playback) checkSinkOpen(gen uint64) error {
	p.mu.Lock()
	if gen != p.gen {
		p.mu.Unlock()
		return errStaleChunk
	}
	if p.sinkChecked || p.sinkDone == nil {
		p.mu.Unlock()
		return nil
	}
	done := p.sinkDone
	p.mu.Unlock()

	select {
	case err := <-done:
		// Put it back: closeProcess still needs the result.
		done <- err
		p.logSinkDeath("open", err)
		p.closeProcess()
		return err
	case <-p.stopCh:
		return errStaleChunk
	case <-time.After(100 * time.Millisecond):
	}
	p.mu.Lock()
	if gen != p.gen {
		p.mu.Unlock()
		return errStaleChunk
	}
	// Only mark checked if this is still the sink we waited on;
	// a Flush may have replaced it meanwhile.
	if p.sinkDone == done {
		p.sinkChecked = true
	}
	p.mu.Unlock()
	return nil
}

func (p *Playback) logSinkDeath(where string, err error) {
	p.mu.Lock()
	tail := p.sinkStderr
	p.mu.Unlock()
	msg := ""
	if tail != nil {
		msg = tail.String()
	}
	log.Printf("playback: sink died on %s (%v): %s", where, err, msg)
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
	done := p.sinkDone
	p.cmd = nil
	p.stdin = nil
	p.sinkDone = nil
	p.sinkStderr = nil
	p.sinkChecked = false
	p.playing = false
	p.outputLevel = 0
	p.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && done != nil {
		<-done
	} else if cmd != nil {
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
	if math.IsNaN(v) {
		return 0
	}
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
		// Local WAV/alarm/startup files are 24kHz mono while raw hw:0,2
		// only accepts 48kHz stereo; route through plughw: so ALSA plug
		// converts transparently without requiring ffmpeg.
		dev := ALSADevice()
		if strings.HasPrefix(dev, "hw:") {
			dev = "plug" + dev
		}
		if strings.EqualFold(filepath.Ext(path), ".wav") {
			return exec.CommandContext(ctx, aplayPath, "-q", "-D", dev, path).Run()
		}
		ffmpegPath := executil.Resolve("ffmpeg")
		ff := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-i", path, "-f", "wav", "-")
		pa := exec.CommandContext(ctx, aplayPath, "-q", "-D", dev)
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
