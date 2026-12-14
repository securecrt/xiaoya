package music

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"xiaoya-ai/internal/audio"
	"xiaoya-ai/internal/executil"
)

// LocalPlayer plays Soda Music tracks on the speaker itself:
// sodam-svc serves the untouched upstream m4a file, this player
// demuxes AAC frames out of the MP4 container as bytes arrive,
// wraps them in ADTS, decodes with faad, resamples to 48 kHz and
// feeds the ALSA sink. Pause/seek/position are local; the service
// only owns the queue. Playback position is counted from PCM
// frames written to the sink, so lyrics sync to what is heard.
type LocalPlayer struct {
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	hardware    bool
	session     *playSession
	seq         uint64
	demuxCache  map[string]demuxCacheEntry

	onSpectrum    func([6]float64)
	onStateChange func(bool)
	// onFinished fires once per track that ends on its own
	// (natural EOF or decode failure), never for Stop/Seek/replace.
	// The controller advances the service queue with the
	// (queueGen, trackID) handshake.
	onFinished func(trackID string, queueGen uint64, positionSeconds float64, err error)
	httpClient *http.Client
}

type playSession struct {
	seq       uint64
	track     Track
	queueGen  uint64
	baseURL   string
	offsetSec float64
	cancel    context.CancelFunc
	done      chan struct{}

	pauseMu   sync.Mutex
	pauseCond *sync.Cond
	paused    bool
	// sinkHeld is true while the pump owns an open sink (set
	// before opening, cleared after the sink process exits).
	// Pause waits on it: pausing is a handshake that the
	// playback device is released, not just a flag flip.
	sinkHeld   bool
	terminated bool
	// pauseNotify wakes the pump out of its read select so it
	// can close the sink promptly on pause even when no PCM
	// chunk is arriving.
	pauseNotify chan struct{}
	loading     atomic.Bool
	// framesWritten counts 48 kHz stereo frames handed to the sink.
	framesWritten atomic.Int64
	durationSec   atomic.Uint64 // float64 bits; 0 = unknown
}

func NewLocalPlayer(hardwareEnabled bool) *LocalPlayer {
	return &LocalPlayer{
		hardware:   hardwareEnabled,
		demuxCache: map[string]demuxCacheEntry{},
		httpClient: newHTTPClient(),
	}
}

func (p *LocalPlayer) SetCallbacks(onSpectrum func([6]float64), onStateChange func(bool), onFinished func(string, uint64, float64, error)) {
	p.mu.Lock()
	p.onSpectrum = onSpectrum
	p.onStateChange = onStateChange
	p.onFinished = onFinished
	p.mu.Unlock()
}

// Play starts track from offsetSec, replacing any current session.
// startPaused creates the session already paused: the pipeline
// loads but the ALSA sink is not opened until Resume, so a track
// requested mid-conversation never contends with TTS playback for
// the single playback device.
func (p *LocalPlayer) Play(baseURL string, track Track, queueGen uint64, offsetSec float64, startPaused bool) {
	if baseURL == "" || track.ID == "" || !p.hardware {
		return
	}
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.stopLocked()
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.seq++
	s := &playSession{
		seq:       p.seq,
		track:     track,
		queueGen:  queueGen,
		baseURL:   baseURL,
		offsetSec: offsetSec,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	s.pauseCond = sync.NewCond(&s.pauseMu)
	s.paused = startPaused
	s.pauseNotify = make(chan struct{}, 1)
	s.loading.Store(true)
	if track.DurationSeconds > 0 {
		s.durationSec.Store(float64bits(float64(track.DurationSeconds)))
	}
	p.session = s
	cb := p.onStateChange
	p.mu.Unlock()
	if cb != nil {
		cb(true)
	}
	go p.run(ctx, s)
}

// Stop ends playback immediately (sink killed, download cancelled).
func (p *LocalPlayer) Stop() {
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.stopLocked()
}

func (p *LocalPlayer) stopLocked() {
	p.mu.Lock()
	s := p.session
	p.session = nil
	specCb := p.onSpectrum
	stateCb := p.onStateChange
	p.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	s.wakePaused()
	<-s.done
	if specCb != nil {
		specCb([6]float64{})
	}
	if stateCb != nil {
		stateCb(false)
	}
}

// Pause freezes the pipeline in place and releases the playback
// device. It returns only after the pump has closed the sink
// (sink process exited), so a conversation starting right after
// Pause can open the device without contention. Returns false
// when nothing is playing.
func (p *LocalPlayer) Pause() bool {
	s := p.current()
	if s == nil {
		return false
	}
	s.pauseMu.Lock()
	was := s.paused
	s.paused = true
	s.notifyPauseLocked()
	for s.sinkHeld && s.paused && !s.terminated {
		s.pauseCond.Wait()
	}
	s.pauseMu.Unlock()
	return !was
}

// notifyPauseLocked wakes the pump read select. Caller holds
// pauseMu; the send is non-blocking (one pending wake is enough,
// the pump re-reads the paused flag).
func (s *playSession) notifyPauseLocked() {
	select {
	case s.pauseNotify <- struct{}{}:
	default:
	}
}

func (p *LocalPlayer) Resume() bool {
	s := p.current()
	if s == nil {
		return false
	}
	s.pauseMu.Lock()
	was := s.paused
	s.paused = false
	s.notifyPauseLocked()
	s.pauseCond.Broadcast()
	s.pauseMu.Unlock()
	return was
}

func (s *playSession) wakePaused() {
	s.pauseMu.Lock()
	s.terminated = true
	s.notifyPauseLocked()
	s.pauseCond.Broadcast()
	s.pauseMu.Unlock()
}

// waitWhilePaused blocks the PCM writer while paused; ctx
// cancellation (Stop/Seek/replace) releases it.
func (s *playSession) waitWhilePaused(ctx context.Context) {
	s.pauseMu.Lock()
	for s.paused && ctx.Err() == nil {
		s.pauseCond.Wait()
	}
	s.pauseMu.Unlock()
}

func (p *LocalPlayer) current() *playSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.session
}

// IsActive reports whether a track session exists (loading,
// playing or paused) — the wake-barge-in and LED gates key on it.
func (p *LocalPlayer) IsActive() bool { return p.current() != nil }

// IsPlaying reports whether a track is actively outputting audio
// (session exists and is not paused).
func (p *LocalPlayer) IsPlaying() bool {
	s := p.current()
	if s == nil {
		return false
	}
	s.pauseMu.Lock()
	paused := s.paused
	s.pauseMu.Unlock()
	return !paused
}

func (p *LocalPlayer) IsPaused() bool {
	s := p.current()
	if s == nil {
		return false
	}
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	return s.paused
}

// Seek restarts the current track at the given position.
func (p *LocalPlayer) Seek(seconds float64) bool {
	s := p.current()
	if s == nil {
		return false
	}
	if seconds < 0 {
		seconds = 0
	}
	p.Play(s.baseURL, s.track, s.queueGen, seconds, p.IsPaused())
	return true
}

type PlayerSnapshot struct {
	Active          bool
	State           string // stopped | loading | playing | paused
	TrackID         string
	QueueGen        uint64
	PositionSeconds float64
	DurationSeconds float64
}

const sinkBufferSeconds = 0.12

func (s *playSession) position() float64 {
	pos := s.offsetSec + float64(s.framesWritten.Load())/48000 - sinkBufferSeconds
	if pos < s.offsetSec {
		pos = s.offsetSec
	}
	if pos < 0 {
		pos = 0
	}
	return pos
}

func (p *LocalPlayer) Snapshot() PlayerSnapshot {
	s := p.current()
	if s == nil {
		return PlayerSnapshot{State: "stopped"}
	}
	state := "playing"
	if s.loading.Load() {
		state = "loading"
	}
	s.pauseMu.Lock()
	if s.paused {
		state = "paused"
	}
	s.pauseMu.Unlock()
	return PlayerSnapshot{
		Active:          true,
		State:           state,
		TrackID:         s.track.ID,
		QueueGen:        s.queueGen,
		PositionSeconds: s.position(),
		DurationSeconds: float64frombits(s.durationSec.Load()),
	}
}

func float64bits(f float64) uint64 { return math.Float64bits(f) }

func float64frombits(u uint64) float64 { return math.Float64frombits(u) }

func (p *LocalPlayer) run(ctx context.Context, s *playSession) {
	defer s.cancel()
	defer close(s.done)
	err := p.playOnce(ctx, s)
	if ctx.Err() != nil {
		return // stopped/replaced/seeked: not a finish
	}
	// Natural end or failure: clear ourselves if still current,
	// then hand the queue advance to the controller.
	p.mu.Lock()
	if p.session == s {
		p.session = nil
	}
	cb := p.onFinished
	specCb := p.onSpectrum
	stateCb := p.onStateChange
	p.mu.Unlock()
	if specCb != nil {
		specCb([6]float64{})
	}
	if stateCb != nil {
		stateCb(false)
	}
	if err != nil {
		log.Printf("music: track %s ended with error: %v", s.track.ID, err)
	}
	if cb != nil {
		cb(s.track.ID, s.queueGen, s.position(), err)
	}
}

func trackFileURL(baseURL, trackID string) string {
	return baseURL + "/track.m4a?id=" + url.QueryEscape(trackID)
}

func newHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		// /track.m4a may block while the service downloads an
		// uncached track from upstream before first byte.
		ResponseHeaderTimeout: 90 * time.Second,
	}}
}

// fetchDemux gets the sample table: cached per track, otherwise a
// Range read of the file head (moov sits before mdat).
type demuxCacheEntry struct {
	demux    *mp4Demux
	fileSize int64
}

func (p *LocalPlayer) fetchDemux(ctx context.Context, client *http.Client, s *playSession) (*mp4Demux, error) {
	fileURL := trackFileURL(s.baseURL, s.track.ID)
	// On cache hit, probe total size with a 1-byte Range request instead
	// of downloading 256 KiB before checking the cache.
	p.mu.Lock()
	cached, hasCached := p.demuxCache[s.track.ID]
	p.mu.Unlock()
	if hasCached && cached.fileSize > 0 {
		if _, total, err := rangeGet(ctx, client, fileURL, 0, 0); err == nil && total == cached.fileSize {
			return cached.demux, nil
		}
	}
	head, total, err := rangeGet(ctx, client, fileURL, 0, 256*1024-1)
	if err != nil {
		return nil, err
	}
	moov, moovEnd, err := locateMoov(head)
	if err != nil {
		return nil, err
	}
	if moovEnd > int64(len(head)) {
		head, total, err = rangeGet(ctx, client, fileURL, 0, moovEnd-1)
		if err != nil {
			return nil, err
		}
		moov, _, err = locateMoov(head)
		if err != nil {
			return nil, err
		}
	}
	d, err := parseMoov(head[moov.start:moov.end])
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	// Keep only the latest few tables; queues move forward.
	if len(p.demuxCache) >= 4 {
		p.demuxCache = map[string]demuxCacheEntry{}
	}
	p.demuxCache[s.track.ID] = demuxCacheEntry{demux: d, fileSize: total}
	p.mu.Unlock()
	return d, nil
}

// locateMoov finds the moov box in a file-head buffer. It returns
// the box (payload offsets into head) and the absolute end offset
// of the box, which may exceed len(head) when the head was short.
func locateMoov(head []byte) (mp4Box, int64, error) {
	off := 0
	for off+8 <= len(head) {
		size := int64(binary.BigEndian.Uint32(head[off : off+4]))
		typ := string(head[off+4 : off+8])
		header := int64(8)
		if size == 1 {
			if off+16 > len(head) {
				break
			}
			size = int64(binary.BigEndian.Uint64(head[off+8 : off+16]))
			header = 16
		}
		if size < header {
			return mp4Box{}, 0, fmt.Errorf("music demux: bad box %s size %d", typ, size)
		}
		if typ == "moov" {
			end := int64(off) + size
			boxEnd := end
			if boxEnd > int64(len(head)) {
				boxEnd = int64(len(head))
			}
			return mp4Box{typ: typ, start: off + int(header), end: int(boxEnd)}, end, nil
		}
		if typ == "mdat" {
			break // moov after mdat: not faststart, unsupported
		}
		off += int(size)
	}
	return mp4Box{}, 0, fmt.Errorf("music demux: moov not found in file head")
}

func rangeGet(ctx context.Context, client *http.Client, url string, start, end int64) ([]byte, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, 0, fmt.Errorf("music track file: HTTP %d: %s", resp.StatusCode, snippet)
	}
	var total int64
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		var lo, hi int64
		if _, err := fmt.Sscanf(cr, "bytes %d-%d/%d", &lo, &hi, &total); err != nil {
			total = 0
		}
	} else if resp.ContentLength > 0 && start == 0 {
		total = resp.ContentLength
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	return data, total, err
}

func faadPath() string {
	if p := os.Getenv("XIAOYA_FAAD_PATH"); p != "" {
		return p
	}
	if resolved := executil.Resolve("faad"); resolved != "faad" {
		return resolved
	}
	if _, err := os.Stat("/usr/local/share/faad"); err == nil {
		return "/usr/local/share/faad"
	}
	return "faad"
}

const pcmStallTimeout = 20 * time.Second

func (p *LocalPlayer) playOnce(ctx context.Context, s *playSession) error {
	client := p.httpClient
	if client == nil {
		client = newHTTPClient()
	}
	demux, err := p.fetchDemux(ctx, client, s)
	if err != nil {
		return err
	}
	if demux.durationSeconds > 0 {
		s.durationSec.Store(float64bits(demux.durationSeconds))
	}
	startIdx := demux.sampleIndexAt(s.offsetSec)
	if startIdx >= len(demux.samples) {
		return nil // seeked past the end: counts as finished
	}
	// The true start position is the frame boundary we jump to.
	s.offsetSec = float64(startIdx) * 1024 / float64(demux.sampleRate)

	// Stream the file from the first needed frame. Samples are in
	// file order; gaps between chunks are skipped forward.
	fileURL := trackFileURL(s.baseURL, s.track.ID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", demux.samples[startIdx].offset))
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("music track file: HTTP %d: %s", resp.StatusCode, snippet)
	}
	// A 200 means the service ignored Range; then the body starts
	// at file offset 0 and the feeder skips to the first frame.
	bodyStart := demux.samples[startIdx].offset
	if resp.StatusCode == http.StatusOK {
		bodyStart = 0
	}

	// faad runs under a child context: when the PCM pump exits
	// for any reason (sink death, stall, stop), cancelling it
	// kills faad and unblocks the feeder. Without this the
	// teardown waited on feedDone while faad sat blocked on a
	// full stdout pipe nobody was draining — the session froze
	// in "playing" forever with a zombie sink.
	faadCtx, killFaad := context.WithCancel(ctx)
	defer killFaad()
	faad := executil.CommandContext(faadCtx, faadPath(), "-q", "-w", "-")
	faadIn, err := faad.StdinPipe()
	if err != nil {
		return err
	}
	faadOut, err := faad.StdoutPipe()
	if err != nil {
		return err
	}
	if err := faad.Start(); err != nil {
		return fmt.Errorf("music: start faad: %w", err)
	}
	feedDone := make(chan error, 1)
	go func() {
		feedDone <- feedFrames(ctx, resp.Body, bodyStart, demux, startIdx, faadIn)
		_ = faadIn.Close()
	}()

	// faad emits a WAV header, then S16 stereo PCM at source rate.
	rate, channels, err := readWAVHeader(faadOut)
	if err != nil {
		killFaad()
		_ = resp.Body.Close()
		feedErr := <-feedDone
		waitErr := faad.Wait()
		return fmt.Errorf("%w (feed: %v, faad exit: %v)", err, feedErr, waitErr)
	}
	if channels != 2 {
		killFaad()
		_ = resp.Body.Close()
		<-feedDone
		_ = faad.Wait()
		return fmt.Errorf("music: faad output %d channels, want stereo", channels)
	}

	resamp := newResampler(rate, 48000)
	var analyzer spectrumAnalyzer
	readErr := p.pumpPCM(ctx, s, faadOut, resamp, &analyzer)
	killFaad()
	_ = resp.Body.Close()
	feedErr := <-feedDone
	_ = faad.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if readErr != nil {
		return readErr
	}
	// A feeder error after the pump already failed (or finished)
	// is teardown noise from killing faad, not a track failure.
	if feedErr != nil && ctx.Err() == nil && readErr == nil {
		// Only surface it when the pump ended cleanly at EOF but
		// the file stream broke mid-track.
		if s.position() < float64frombits(s.durationSec.Load())-2 {
			return feedErr
		}
	}
	return nil
}

// feedFrames copies AAC frames from the file body into faad as
// ADTS. It blocks on faad stdin when downstream is paused or the
// sink paces playback, which throttles the download naturally.
func feedFrames(ctx context.Context, body io.Reader, bodyStart int64, demux *mp4Demux, startIdx int, w io.Writer) error {
	pos := bodyStart
	buf := make([]byte, 64*1024)
	for i := startIdx; i < len(demux.samples); i++ {
		sample := demux.samples[i]
		if sample.offset < pos {
			return fmt.Errorf("music demux: sample %d offset %d behind stream %d", i, sample.offset, pos)
		}
		if gap := sample.offset - pos; gap > 0 {
			if _, err := io.CopyN(io.Discard, body, gap); err != nil {
				return fmt.Errorf("music track file skip: %w", err)
			}
			pos += gap
		}
		if cap(buf) < sample.size {
			buf = make([]byte, sample.size)
		}
		frame := buf[:sample.size]
		if _, err := io.ReadFull(body, frame); err != nil {
			return fmt.Errorf("music track file read frame %d: %w", i, err)
		}
		pos += int64(sample.size)
		header, err := demux.adtsHeader(sample.size)
		if err != nil {
			return err
		}
		if _, err := w.Write(header[:]); err != nil {
			return err
		}
		if _, err := w.Write(frame); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

func readWAVHeader(r io.Reader) (rate, channels int, err error) {
	// Walk RIFF chunks until data; faad writes a plain 44-byte
	// header, but do not depend on that.
	var riff [12]byte
	if _, err := io.ReadFull(r, riff[:]); err != nil {
		return 0, 0, fmt.Errorf("music: read faad WAV header: %w", err)
	}
	if string(riff[0:4]) != "RIFF" || string(riff[8:12]) != "WAVE" {
		return 0, 0, fmt.Errorf("music: faad output is not WAV")
	}
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return 0, 0, fmt.Errorf("music: read faad WAV chunk: %w", err)
		}
		size := int64(binary.LittleEndian.Uint32(hdr[4:8]))
		switch string(hdr[0:4]) {
		case "fmt ":
			body := make([]byte, size)
			if _, err := io.ReadFull(r, body); err != nil {
				return 0, 0, err
			}
			if len(body) >= 16 {
				channels = int(binary.LittleEndian.Uint16(body[2:4]))
				rate = int(binary.LittleEndian.Uint32(body[4:8]))
			}
		case "data":
			if rate == 0 {
				return 0, 0, fmt.Errorf("music: faad WAV has no fmt chunk")
			}
			return rate, channels, nil
		default:
			if _, err := io.CopyN(io.Discard, r, size); err != nil {
				return 0, 0, err
			}
		}
		if size%2 == 1 {
			if _, err := io.CopyN(io.Discard, r, 1); err != nil {
				return 0, 0, err
			}
		}
	}
}

// sinkProc is one ALSA sink process. The playback device is
// single-owner: TTS playback and music cannot hold it at once
// (verified on device: the second aplay open fails and exits).
// The pump therefore owns the sink lifecycle: opened lazily on
// the first write after resume, closed on pause so conversation
// TTS can open the device, and reopened with retry when it dies
// under contention (session-end chime, TTS tail).
type sinkProc struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	done    chan error
	stderr  *tailBuffer
	checked bool // survived the open grace period
}

type tailBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *tailBuffer) Write(b []byte) (int, error) {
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

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

func openSink(ctx context.Context) (*sinkProc, error) {
	cmd := audio.SinkCommand(ctx, audio.SinkSpec{Rate: 48000, Channels: 2, LatencyMs: 120})
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	sp := &sinkProc{cmd: cmd, in: in, done: make(chan error, 1), stderr: &tailBuffer{}}
	cmd.Stderr = sp.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("music: start sink: %w", err)
	}
	go func() { sp.done <- cmd.Wait() }()
	return sp, nil
}

// close releases the device: stdin EOF lets the sink drain its
// buffer and exit; a dead sink returns immediately.
func (sp *sinkProc) close() error {
	_ = sp.in.Close()
	return <-sp.done
}

func (sp *sinkProc) exited() (error, bool) {
	select {
	case err := <-sp.done:
		// Put it back: close() still needs the result.
		sp.done <- err
		return err, true
	default:
		return nil, false
	}
}

// sinkRetryWindow bounds reopening a contended device. The
// holders it waits out are the session-end chime and TTS tail
// (idle sink release ~2.5 s); a device still busy after this is
// a real failure and must surface, not freeze the session.
const sinkRetryWindow = 10 * time.Second

// fadeInTotalFrames is the music fade-in length: 400 ms at
// 48 kHz stereo.
const fadeInTotalFrames = 48000 * 400 / 1000

// applyFadeIn scales s16le stereo PCM by a linear ramp that
// reaches unity fadeInTotalFrames after the sink (re)opened.
// remaining is frames left in the ramp before this chunk; the
// returned value is what remains after it. Input is not mutated
// (write retries reuse the chunk).
func applyFadeIn(pcm []byte, remaining int) ([]byte, int) {
	frames := len(pcm) / 4
	out := make([]byte, len(pcm))
	copy(out, pcm)
	for i := 0; i < frames && remaining > 0; i++ {
		gain := 1 - float64(remaining)/fadeInTotalFrames
		for ch := 0; ch < 2; ch++ {
			off := i*4 + ch*2
			v := int16(binary.LittleEndian.Uint16(out[off:]))
			binary.LittleEndian.PutUint16(out[off:],
				uint16(int16(float64(v)*gain)))
		}
		remaining--
	}
	return out, remaining
}

func (p *LocalPlayer) pumpPCM(ctx context.Context, s *playSession, src io.Reader, resamp *resampler, analyzer *spectrumAnalyzer) error {
	pumpCtx, cancelPump := context.WithCancel(ctx)
	defer cancelPump()
	type readResult struct {
		data []byte
		err  error
	}
	reads := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 16384)
		var rem [3]byte
		remLen := 0
		for {
			n, rerr := src.Read(buf)
			var chunk []byte
			if n > 0 {
				total := remLen + n
				aligned := total - (total % 4)
				if aligned > 0 {
					chunk = make([]byte, aligned)
					if remLen > 0 {
						copy(chunk, rem[:remLen])
					}
					copy(chunk[remLen:], buf[:aligned-remLen])
				}
				leftover := total - aligned
				if leftover > 0 {
					if aligned >= remLen {
						copy(rem[:leftover], buf[aligned-remLen:n])
					} else {
						// Very small read (< 4 bytes total): append to rem.
						copy(rem[remLen:remLen+n], buf[:n])
					}
				}
				remLen = leftover
			}
			if len(chunk) > 0 || rerr != nil {
				select {
				case reads <- readResult{data: chunk, err: rerr}:
				case <-pumpCtx.Done():
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	var sink *sinkProc
	// fadeInFrames counts down a short gain ramp applied whenever
	// audio (re)starts on a fresh sink: track start, resume after
	// a conversation pause, seek. Music resuming at full level
	// the instant speech ends sounds abrupt; 400 ms is long
	// enough to soften the edge, short enough not to feel like
	// the volume is wrong.
	fadeInFrames := 0
	closeSink := func() {
		if sink != nil {
			_ = sink.close()
			sink = nil
		}
		s.pauseMu.Lock()
		if s.sinkHeld {
			s.sinkHeld = false
			s.pauseCond.Broadcast()
		}
		s.pauseMu.Unlock()
	}
	defer closeSink()
	write := func(pcm []byte) error {
		if len(pcm) == 0 {
			return nil
		}
		appliedFade := false
		var retryDeadline time.Time
		for {
			if p.IsPaused() {
				// Release the device for conversation TTS.
				closeSink()
				retryDeadline = time.Time{}
				s.waitWhilePaused(ctx)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if sink == nil {
				// Claim the device under pauseMu together with
				// the paused check: Pause either lands first
				// (we wait above) or waits for sinkHeld to
				// clear, never both-open.
				s.pauseMu.Lock()
				if s.paused && ctx.Err() == nil {
					s.pauseMu.Unlock()
					continue
				}
				s.sinkHeld = true
				s.pauseMu.Unlock()
				fadeInFrames = fadeInTotalFrames
				sp, err := openSink(ctx)
				if err != nil {
					closeSink()
					return err
				}
				sink = sp
			}
			if !appliedFade && fadeInFrames > 0 {
				pcm, fadeInFrames = applyFadeIn(pcm, fadeInFrames)
				appliedFade = true
			}
			if !sink.checked {
				// A sink that cannot open the device exits
				// immediately, but its stdin pipe can absorb
				// chunks before the write side notices. Give
				// the exit a grace period to land before the
				// first write so busy-device death is detected
				// deterministically, not by pipe-buffer luck.
				select {
				case <-ctx.Done():
					return ctx.Err()
				case err := <-sink.done:
					sink.done <- err
				case <-time.After(100 * time.Millisecond):
					sink.checked = true
				}
			}
			var werr error
			if sink.checked {
				_, werr = sink.in.Write(pcm)
			} else {
				werr = fmt.Errorf("music sink exited on open")
			}
			if werr == nil {
				// A sink that died on open (device busy) can
				// still absorb one chunk into its stdin pipe
				// buffer; check before counting the frames.
				if _, dead := sink.exited(); !dead {
					break
				}
				werr = fmt.Errorf("music sink exited on open")
			}
			// Sink died: log its stderr, release, and retry
			// the same chunk on a fresh sink while the device
			// contention window lasts.
			serr := sink.close()
			log.Printf("music: sink died (%v, exit %v): %s", werr, serr, sink.stderr.String())
			sink = nil
			s.pauseMu.Lock()
			s.sinkHeld = false
			s.pauseCond.Broadcast()
			s.pauseMu.Unlock()
			if retryDeadline.IsZero() {
				retryDeadline = time.Now().Add(sinkRetryWindow)
			}
			if time.Now().After(retryDeadline) {
				return fmt.Errorf("music sink unavailable: %w", werr)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		s.loading.Store(false)
		s.framesWritten.Add(int64(len(pcm) / 4))
		p.mu.Lock()
		specCb := p.onSpectrum
		p.mu.Unlock()
		if specCb != nil {
			specCb(analyzer.analyzePCM48kStereo(pcm))
		}
		return nil
	}
	// Prebuffer: while paused (a conversation holds the device,
	// e.g. the session that just ordered this track), keep
	// downloading/demuxing/decoding into a bounded PCM buffer
	// instead of blocking on the first chunk. When the farewell
	// finishes and Resume lands, the sink opens onto seconds of
	// ready audio and music starts with no decode gap. 3 s of
	// 48 kHz stereo s16 is 576 KB; beyond that, ordinary pipe
	// backpressure throttles the download.
	const prebufferCapBytes = 48000 * 4 * 3
	var prebuf [][]byte
	prebufBytes := 0
	flushPrebuf := func() error {
		if len(prebuf) == 0 {
			return nil
		}
		log.Printf("music: resume with %d ms prebuffered PCM",
			prebufBytes/4*1000/48000)
		for _, chunk := range prebuf {
			if err := write(chunk); err != nil {
				return err
			}
		}
		prebuf = nil
		prebufBytes = 0
		return nil
	}
	stall := time.NewTimer(pcmStallTimeout)
	defer stall.Stop()
	for {
		if !stall.Stop() {
			select {
			case <-stall.C:
			default:
			}
		}
		// The stall watchdog only runs while actually playing;
		// paused sessions may sit silent indefinitely.
		if !p.IsPaused() {
			stall.Reset(pcmStallTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.pauseNotify:
			// Paused while no PCM was arriving: release the
			// device now, not at the next chunk. The prebuffer
			// branch below must not bypass this either: a
			// paused pump diverting chunks into the prebuffer
			// otherwise leaves the sink open holding the
			// device against conversation TTS.
			if p.IsPaused() {
				closeSink()
			}
			continue
		case <-stall.C:
			if p.IsPaused() {
				continue
			}
			return fmt.Errorf("music: no decoded PCM for %s", pcmStallTimeout)
		case r := <-reads:
			if len(r.data) > 0 {
				chunk := resamp.process(r.data, false)
				if p.IsPaused() && prebufBytes < prebufferCapBytes {
					closeSink()
					prebuf = append(prebuf, chunk)
					prebufBytes += len(chunk)
				} else {
					if p.IsPaused() {
						// Buffer full: wait out the pause, then
						// flush before this chunk to keep order.
						closeSink()
						s.waitWhilePaused(ctx)
						if ctx.Err() != nil {
							return ctx.Err()
						}
					}
					if err := flushPrebuf(); err != nil {
						return err
					}
					if err := write(chunk); err != nil {
						return err
					}
				}
			}
			if r.err != nil {
				if r.err == io.EOF {
					// Whole track may sit in the prebuffer; it
					// still has to play out after the pause.
					if tail := resamp.process(nil, true); len(tail) > 0 {
						prebuf = append(prebuf, tail)
						prebufBytes += len(tail)
					}
					if p.IsPaused() {
						closeSink()
					}
					s.waitWhilePaused(ctx)
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return flushPrebuf()
				}
				return r.err
			}
		}
	}
}
